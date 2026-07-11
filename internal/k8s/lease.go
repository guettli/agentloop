package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// Lease mirrors coordination.k8s.io/v1 Lease. We only define the fields the
// leader election loop reads or writes; missing fields are preserved by the
// API server on PATCH.
type Lease struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     LeaseSpec  `json:"spec"`
}

// ObjectMeta is the trimmed Kubernetes ObjectMeta. ResourceVersion is the
// optimistic-concurrency token: PUT/PATCH requests carrying a stale value are
// rejected with 409 Conflict, which the election loop maps to "someone else
// updated the Lease, try again".
//
// Labels is decoded from list responses so the JobDispatcher's Adopt loop can
// route a worker Job back to its issue via the agentloop.io/issue label. It is
// omitempty so Lease writes (which never carry labels) stay compact.
type ObjectMeta struct {
	Name            string            `json:"name,omitempty"`
	Namespace       string            `json:"namespace,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

// LeaseSpec follows the upstream v1.LeaseSpec. RFC3339Nano timestamps and an
// integer LeaseDurationSeconds are enough to express "this holder is good until
// AcquireTime + LeaseDurationSeconds" — that's all leader election needs.
type LeaseSpec struct {
	HolderIdentity       string `json:"holderIdentity,omitempty"`
	LeaseDurationSeconds *int32 `json:"leaseDurationSeconds,omitempty"`
	AcquireTime          string `json:"acquireTime,omitempty"`
	RenewTime            string `json:"renewTime,omitempty"`
	LeaseTransitions     int32  `json:"leaseTransitions,omitempty"`
}

// LeaderElectionConfig configures one round of leader election. Sensible
// defaults match the upstream client-go defaults so behaviour matches what an
// operator familiar with controller-runtime would expect.
type LeaderElectionConfig struct {
	// Namespace and Name identify the Lease object. The Lease is created
	// lazily on the first acquire.
	Namespace string
	Name      string
	// Identity is the unique holder identity, typically the Pod's name. Two
	// concurrent processes must never share an Identity, otherwise both will
	// believe they hold the Lease.
	Identity string
	// LeaseDuration is how long an acquired Lease is valid without a renew.
	// Followers wait this long after the last RenewTime before stealing.
	LeaseDuration time.Duration
	// RenewDeadline bounds how long the leader is willing to keep trying to
	// renew before giving up and stepping down (lease is then stolen by a
	// follower). Must be shorter than LeaseDuration.
	RenewDeadline time.Duration
	// RetryPeriod is the poll interval for both candidates trying to acquire
	// and the leader trying to renew.
	RetryPeriod time.Duration
	// OnStartedLeading is called once on a goroutine the first time this
	// process becomes the leader. The ctx is cancelled when the lease is lost
	// so the callback can wind down.
	OnStartedLeading func(ctx context.Context)
	// OnStoppedLeading is called once after the leader loop returns (the
	// ctx given to OnStartedLeading was cancelled, the lease was lost, or
	// OnStartedLeading returned). Useful for cleanup logging.
	OnStoppedLeading func()
}

func (c *LeaderElectionConfig) applyDefaults() {
	if c.LeaseDuration == 0 {
		c.LeaseDuration = 30 * time.Second
	}
	if c.RenewDeadline == 0 {
		c.RenewDeadline = 20 * time.Second
	}
	if c.RetryPeriod == 0 {
		c.RetryPeriod = 5 * time.Second
	}
}

// RunLeaderElection blocks until ctx is cancelled, repeatedly campaigning to
// acquire the Lease and, once held, renewing it for as long as possible. The
// algorithm is a simplified port of client-go's leaderelection package: enough
// for agentloop's single-Lease, single-leader requirement without pulling in
// the full client-go dependency.
//
// The function returns ctx.Err() on a clean shutdown, or a wrapping error if
// API access is fundamentally broken (e.g. RBAC denies Lease access — in that
// case there is no point looping forever).
func (c *Client) RunLeaderElection(ctx context.Context, cfg LeaderElectionConfig) error {
	cfg.applyDefaults()
	if cfg.Identity == "" {
		return errors.New("k8s: leader election requires a non-empty identity")
	}
	if cfg.RenewDeadline >= cfg.LeaseDuration {
		return errors.New("k8s: RenewDeadline must be shorter than LeaseDuration")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if acquired, err := c.tryAcquire(ctx, cfg); err != nil {
			if denied(err) {
				return fmt.Errorf("k8s: cannot access Lease (check RBAC): %w", err)
			}
			slog.ErrorContext(ctx, "lease acquire failed", "component", "leader-election", "err", err)
		} else if acquired {
			c.lead(ctx, cfg)
		}
		if err := sleep(ctx, cfg.RetryPeriod); err != nil {
			return err
		}
	}
}

// denied returns true when err is a 401/403 — those indicate misconfigured
// RBAC, which an exponential-backoff loop cannot fix, so we return the error
// from RunLeaderElection and let the operator see it in the logs.
func denied(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code == http.StatusUnauthorized || ae.Code == http.StatusForbidden
	}
	return false
}

// tryAcquire creates the Lease if it does not exist, or updates it to point at
// us when the current holder's lease has expired. Returns true when we hold the
// lease afterwards. A 409 Conflict (another candidate updated first) is not an
// error: it just means we lost this round.
func (c *Client) tryAcquire(ctx context.Context, cfg LeaderElectionConfig) (bool, error) {
	now := time.Now()
	existing, err := c.GetLease(ctx, cfg.Namespace, cfg.Name)
	if IsNotFound(err) {
		// First-ever acquire — create the Lease pointing at us.
		lease := newLease(cfg.Namespace, cfg.Name, cfg.Identity, now, cfg.LeaseDuration, 0)
		if err := c.CreateLease(ctx, lease); err != nil {
			if IsConflict(err) {
				return false, nil // a peer raced us; we'll see their Lease next round
			}
			return false, err
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if leaseLive(existing, now) && existing.Spec.HolderIdentity != cfg.Identity {
		return false, nil // valid lease held by someone else; wait it out
	}
	transitions := existing.Spec.LeaseTransitions
	if existing.Spec.HolderIdentity != cfg.Identity {
		transitions++
	}
	updated := newLease(cfg.Namespace, cfg.Name, cfg.Identity, now, cfg.LeaseDuration, transitions)
	updated.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
	if err := c.UpdateLease(ctx, updated); err != nil {
		if IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// lead runs while we hold the lease: it invokes OnStartedLeading on a
// goroutine with a leadership context, and renews the lease until either the
// outer ctx is cancelled or renew fails for RenewDeadline.
func (c *Client) lead(ctx context.Context, cfg LeaderElectionConfig) {
	leaderCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if cfg.OnStartedLeading != nil {
			cfg.OnStartedLeading(leaderCtx)
		}
	}()
	defer func() {
		<-done
		if cfg.OnStoppedLeading != nil {
			cfg.OnStoppedLeading()
		}
	}()

	lastRenew := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.RetryPeriod):
		}
		if err := c.renew(ctx, cfg); err != nil {
			if time.Since(lastRenew) > cfg.RenewDeadline {
				slog.ErrorContext(ctx, "lost lease after renew failures", "component", "leader-election", "err", err)
				cancel()
				return
			}
			slog.WarnContext(ctx, "lease renew failed, will retry", "component", "leader-election", "err", err)
			continue
		}
		lastRenew = time.Now()
	}
}

// renew refreshes RenewTime on the lease. It is implemented as a PATCH so the
// server-side resourceVersion check is not strictly required — but we still
// re-fetch first to notice when someone has stolen the lease (which we treat
// as a renewal failure so lead's RenewDeadline kicks in).
func (c *Client) renew(ctx context.Context, cfg LeaderElectionConfig) error {
	now := time.Now()
	existing, err := c.GetLease(ctx, cfg.Namespace, cfg.Name)
	if err != nil {
		return err
	}
	if existing.Spec.HolderIdentity != cfg.Identity {
		return fmt.Errorf("lease holder is now %q (we are %q)",
			existing.Spec.HolderIdentity, cfg.Identity)
	}
	updated := newLease(cfg.Namespace, cfg.Name, cfg.Identity, now, cfg.LeaseDuration,
		existing.Spec.LeaseTransitions)
	updated.Spec.AcquireTime = existing.Spec.AcquireTime
	updated.Metadata.ResourceVersion = existing.Metadata.ResourceVersion
	return c.UpdateLease(ctx, updated)
}

// newLease constructs a Lease object for the given identity and timestamp.
func newLease(ns, name, identity string, now time.Time, dur time.Duration, transitions int32) *Lease {
	secs := int32(dur.Seconds())
	stamp := now.UTC().Format(time.RFC3339Nano)
	return &Lease{
		Metadata: ObjectMeta{Name: name, Namespace: ns},
		Spec: LeaseSpec{
			HolderIdentity:       identity,
			LeaseDurationSeconds: &secs,
			AcquireTime:          stamp,
			RenewTime:            stamp,
			LeaseTransitions:     transitions,
		},
	}
}

// leaseLive reports whether the lease is still valid (RenewTime within
// LeaseDuration). Treated as "live" only when the timestamp parses; a Lease
// without a parseable RenewTime is effectively expired so a stale CR cannot
// wedge us.
func leaseLive(l *Lease, now time.Time) bool {
	if l.Spec.HolderIdentity == "" || l.Spec.LeaseDurationSeconds == nil {
		return false
	}
	renew, err := time.Parse(time.RFC3339Nano, l.Spec.RenewTime)
	if err != nil {
		return false
	}
	dur := time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
	return now.Before(renew.Add(dur))
}

// sleep blocks for d unless ctx is cancelled first. Returns ctx.Err() on
// cancellation so callers can return that as their exit error.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// GetLease returns the Lease at namespace/name.
func (c *Client) GetLease(ctx context.Context, namespace, name string) (*Lease, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	var out Lease
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s", namespace, name)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateLease creates a new Lease. The body's metadata.namespace must match.
func (c *Client) CreateLease(ctx context.Context, lease *Lease) error {
	ns := lease.Metadata.Namespace
	if ns == "" {
		ns = c.Namespace
		lease.Metadata.Namespace = ns
	}
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases", ns)
	return c.do(ctx, http.MethodPost, path, lease, lease)
}

// UpdateLease replaces an existing Lease. The body must carry the same
// ResourceVersion the server returned on the last Get — otherwise the request
// fails with a 409 Conflict and the caller knows another candidate raced it.
func (c *Client) UpdateLease(ctx context.Context, lease *Lease) error {
	ns := lease.Metadata.Namespace
	if ns == "" {
		ns = c.Namespace
		lease.Metadata.Namespace = ns
	}
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s", ns, lease.Metadata.Name)
	return c.do(ctx, http.MethodPut, path, lease, lease)
}
