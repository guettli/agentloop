package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

// DefaultEnvbuilderImage is the pinned coder/envbuilder image used for
// devcontainer worker mode when the dispatcher's EnvbuilderImage is empty.
const DefaultEnvbuilderImage = "ghcr.io/coder/envbuilder:1.3.0"

// DefaultEnvbuilderCacheRepo is the registry repo envbuilder pushes/pulls built
// devcontainer layers to when the dispatcher's EnvbuilderCacheRepo is empty.
// Envbuilder's cache keys are content-addressed over the .devcontainer
// definition, so a single shared repo is safe across source repos: identical
// layers dedupe and differing definitions never collide. Caching is on
// cluster-wide out of the box; bump the ref to force a fresh build. See issue
// #1189.
//
// The namespace MUST be the one the ghcr-pull push credential owns. The token
// is guettlibot's, and GHCR only lets an account create packages under its own
// namespace: pushing to ghcr.io/guettli/… returned "DENIED: create_package" on
// every build for weeks (the push is best-effort in envbuilder, so it was
// swallowed as a warning — issue #1360), silently disabling the cache and
// forcing a full ~2min rebuild per run. Keep this under guettlibot/.
const DefaultEnvbuilderCacheRepo = "ghcr.io/guettlibot/agentloop-devcontainer-cache"

// ghcrPullSecretName is the kubernetes.io/dockerconfigjson Secret the operator
// creates for private-registry pulls (imagePullSecrets). Its .dockerconfigjson
// key is reused as envbuilder's push/pull credential for the layer cache, so no
// second credential exists to rotate — the token must carry write:packages AND
// own the cache repo's namespace (see DefaultEnvbuilderCacheRepo). See issue
// #1189.
const ghcrPullSecretName = "ghcr-pull"

// envbuilderDockerConfigDir is the directory on the writable /data volume where
// the envbuilder-docker-config init container writes the ghcr-pull dockerconfig,
// and which the worker points DOCKER_CONFIG at so envbuilder authenticates its
// layer-cache push/pull. It lives on /data (not a Secret mount) so envbuilder's
// temp-remount of "/" does not choke on a read-only Secret volume (#1187).
const envbuilderDockerConfigDir = "/data/.docker"

// UnschedulableGrace is how long a worker Pod may sit unschedulable before
// Live stops reporting its run as live. A Pod that cannot be placed is not
// running the agent, but the Job's activeDeadlineSeconds is already counting
// down — so without this the whole runtime budget is spent queueing and the
// run dies of DeadlineExceeded having done nothing (issue #1086). The grace
// period keeps a normal scheduling delay (image pull hasn't started, a node
// is briefly full while another worker exits) from looking like backpressure.
const UnschedulableGrace = 2 * time.Minute

// devcontainerBuildMarginSecs is added to a devcontainer-mode Job's
// activeDeadlineSeconds to cover the in-Pod image build before the agent runs,
// so build time is not charged against the agent's own timeout budget.
const devcontainerBuildMarginSecs = 600

// imagePullMarginSecs covers pulling the worker image once the Pod has been
// placed on a node. It sits on top of the unschedulable grace (see
// WatchdogGrace), which covers only the placement itself.
const imagePullMarginSecs int64 = 60

// watchdogHardKillLeadSecs pushes the Job's activeDeadlineSeconds just past the
// leader's watchdog threshold, so that when a tick does land in between,
// agentloop's own diagnosis — which names the prompt, quotes the last assistant
// messages and links the run page — is preferred over Kubernetes' anonymous
// DeadlineExceeded kill.
//
// It is a precedence rule, not a guarantee: ticks are event-driven with a long
// safety-net interval, so nothing schedules a wake inside this window. A wedged
// worker is normally stopped by the Job deadline instead, which routes through
// Classify -> handleTimeout and therefore through the timeout-resume budget
// rather than straight to NeedSupervisor. Both outcomes are acceptable; only
// the ordering between them is expressed here.
const watchdogHardKillLeadSecs int64 = 60

// workerTerminationGraceSecs is the terminationGracePeriodSeconds set on PV-free
// worker Pods so Kubernetes does not SIGKILL them mid-snapshot at the deadline.
// It must exceed the worker's wind-down window (config.DefaultWindDown, 90s) so
// the environment snapshot (session + working-tree delta) completes, which in
// turn exceeds acpx's own shutdownGrace (25s). See issue #1200.
const workerTerminationGraceSecs int64 = 120

// kindLabel identifies which agentloop lane a worker Job belongs to
// (agent.KindIssue for the label state machine, agent.KindAnswer for the
// mention-answer lane, agent.KindChat for the repo-scoped chat lane). The
// lanes share loop and issue labels, so Adopt relies on this label to keep
// the non-issue lanes' Jobs out of the issue's agent.lock (issue #852). Jobs
// created before the label existed have no kind label and are treated as
// KindIssue for rollout compatibility.
const kindLabel = "agentloop.io/kind"

// JobDispatcher launches each agent run as its own batch/v1.Job and reports
// liveness by polling the Job's status. It is agentloop's only dispatcher
// implementation: one Job per run gives us per-run resource accounting,
// per-run logs (kubectl logs job/<name>), and a clean kill signal (just
// delete the Job).
// GRPCWorkerConfig carries the per-loop constants a PV-free worker needs to run
// off the shared volume (issue #1089): where to reach the leader's RunStore and
// how to reconstruct its clone. Every field is constant for the loop's lifetime
// — the branch is always the base branch (the leader resets its clone to base on
// every dispatch anyway; the agent recovers its PR branch in-session from the
// forge), so nothing here varies per issue or per dispatch.
type GRPCWorkerConfig struct {
	// RepoURL is the forge repo the worker clones fresh (clone.Ensure).
	RepoURL string
	// HeadBranch is the base branch the worker checks out.
	HeadBranch string
	// CredentialHelper is the git credential.helper callback the worker installs
	// into its clone for clone/push auth (workerHelperCmd form).
	CredentialHelper string
	// Endpoint is the RunStore gRPC address the worker dials — the leader's
	// in-cluster Service, reached from a virtual node via Liqo service reflection.
	// The worker authenticates with its Pod-bound token (runstoretoken.go).
	Endpoint string
	// ModelProxyURL, when set, is the daemon's model proxy (#1585). Every
	// worker gets it as AGENTLOOP_MODEL_PROXY_URL and sends its model
	// requests there instead of using a credential of its own.
	ModelProxyURL string
}

type JobDispatcher struct {
	// Client is the in-cluster API client.
	Client *Client

	// Namespace is where worker Jobs are created.
	Namespace string

	// LoopName is the name of the configured loop (loop/REPO-NAME → "REPO-NAME").
	// Used as a Kubernetes label so worker Pods can be selected and counted by
	// loop, and as part of the Job name so two loops never collide.
	LoopName string

	// Template is the PodSpec the operator supplied for worker Pods (loaded
	// from a ConfigMap by Load*Template). The dispatcher overlays
	// container[0].command/args/env for the per-issue invocation but otherwise
	// passes the template through verbatim — that's how SecurityContext,
	// volumes, imagePullSecrets, Secret envFrom etc. are inherited from the
	// operator's manifest without us re-modelling Kubernetes' PodSpec.
	Template PodSpec

	// AgentloopBinary is the absolute path to /usr/local/bin/agentloop (or
	// wherever it lives) inside the worker image. The dispatcher uses it as
	// argv[0] for the worker so a multi-stage image without /bin/sh still
	// runs.
	AgentloopBinary string

	// WorkerImage, when non-empty, overrides container[0].image in the
	// operator's template for this loop's worker Pods. Empty means "keep the
	// template's image" (the cluster-wide default). This is how a loop runs in
	// its own per-repo environment without every loop sharing one hardcoded
	// image in the Job-template ConfigMap.
	//
	// In devcontainer mode (Devcontainer == true) this value is reused as the
	// envbuilder fallback image instead of the worker image itself.
	WorkerImage string

	// DefaultImage is the image this daemon is itself running, resolved from its
	// own Pod at construction (ResolveOwnImage). It fills in any container or
	// initContainer in the template that names no image, so the Job-template
	// ConfigMap does not have to repeat the agentloop image once per container --
	// the Deployment that pins the daemon is the single source, and a bump there
	// reaches workers automatically (issue #476 / gitops#474).
	//
	// Empty means resolution failed; every use falls back to whatever the
	// template specifies, i.e. the pre-#476 behaviour.
	DefaultImage string

	// Devcontainer turns on devcontainer worker mode: container[0] is replaced
	// with coder/envbuilder, which builds the repo's .devcontainer/devcontainer.json
	// in-cluster and runs the agentloop worker inside the result. See
	// overlayDevcontainer.
	Devcontainer bool

	// EnvbuilderImage is the coder/envbuilder image used in devcontainer mode.
	// Empty falls back to DefaultEnvbuilderImage.
	EnvbuilderImage string

	// EnvbuilderCacheRepo is the registry repo envbuilder pushes/pulls built
	// devcontainer layers to, so warm runs reuse layers instead of rebuilding
	// from scratch (issue #1189). Empty falls back to DefaultEnvbuilderCacheRepo,
	// so the layer cache is on cluster-wide out of the box. Bump the ref to force
	// a fresh build.
	EnvbuilderCacheRepo string

	// EnvbuilderCacheSecret is the kubernetes.io/dockerconfigjson Secret with
	// push/pull access to EnvbuilderCacheRepo. Empty means ghcr-pull.
	EnvbuilderCacheSecret string

	// Prebuilds, when non-nil, runs devcontainer workers from prebuilt images
	// (prebuild.go, #1516 A3); see UseDevcontainer. Shared by all dispatchers.
	Prebuilds *Prebuilds

	// prebuiltImage is the prebuilt image of this loop's devcontainer, or ""
	// to build it with envbuilder as before.
	prebuiltImage string

	// GRPC, when non-nil, makes this loop's worker Pods PV-free (issue #1089):
	// the dispatcher tells each worker to route its file I/O over gRPC to the
	// leader's RunStore and to clone the repo itself, instead of sharing the
	// leader's volume. Nil selects the fs backend (shared volume), unchanged.
	GRPC *GRPCWorkerConfig

	// PollInterval bounds how often Live polls the API server. The default
	// (3s) keeps watchStartup snappy without hammering the API.
	PollInterval time.Duration

	// Now is the clock (tests).
	Now func() time.Time

	// UnschedulableGrace overrides the package-level UnschedulableGrace for
	// this dispatcher (tests). Zero means "use the default".
	UnschedulableGrace time.Duration

	// scheduled memoises the Job names whose Pod has been observed with
	// PodScheduled=True. Once a Pod is placed it can never go back to
	// unschedulable, so this is what keeps Live from listing Pods for every
	// running worker on every cache miss — the extra API call is paid once per
	// run, while the Pod is still pending.
	scheduled map[string]bool

	// liveCache memoises Live() lookups for a short window so a busy
	// watchStartup poll loop does not flood the API server. The cache key is
	// the Job name (lock.Info.Match).
	liveCache *liveCache
}

// NewJobDispatcher wires a JobDispatcher with the operator-supplied template,
// read from the ConfigMap on every call. The scheduler's dispatcherFactory
// calls it once per loop per tick, so a ConfigMap edit reaches the next
// dispatch without a daemon restart; a broken template fails that loop's tick
// rather than dispatching from a stale copy.
func NewJobDispatcher(ctx context.Context, client *Client, namespace, loopName, templateConfigMap, agentloopBinary, workerImage string, devcontainer bool) (*JobDispatcher, error) {
	tmpl, err := loadJobTemplate(ctx, client, namespace, templateConfigMap)
	if err != nil {
		return nil, fmt.Errorf("k8s: load job template %s/%s: %w", namespace, templateConfigMap, err)
	}
	// Best-effort: a failure here just means the template must carry its own
	// images, which is what it did before #476. Never fatal to dispatch.
	defaultImage, err := ResolveOwnImage(ctx, client, namespace)
	if err != nil {
		slog.WarnContext(ctx, "could not resolve own image; worker template must specify images itself",
			"component", "dispatcher", "err", err)
	}
	return &JobDispatcher{
		Client:          client,
		Namespace:       namespace,
		LoopName:        loopName,
		Template:        tmpl,
		AgentloopBinary: agentloopBinary,
		WorkerImage:     workerImage,
		DefaultImage:    defaultImage,
		Devcontainer:    devcontainer,
		PollInterval:    3 * time.Second,
		liveCache:       newLiveCache(),
		scheduled:       map[string]bool{},
	}, nil
}

// loadJobTemplate reads the per-Pod-template JSON from a ConfigMap key named
// "pod-spec.json". The operator is free to write YAML or JSON in the source
// manifest; we require JSON here so the dispatcher can unmarshal it directly
// without pulling in a YAML library.
func loadJobTemplate(ctx context.Context, client *Client, namespace, name string) (PodSpec, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", namespace, name)
	if err := client.do(ctx, http.MethodGet, path, nil, &cm); err != nil {
		return nil, err
	}
	raw, ok := cm.Data["pod-spec.json"]
	if !ok {
		return nil, fmt.Errorf("%w: configmap missing key pod-spec.json", ErrTemplateMissing)
	}
	var spec PodSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return nil, fmt.Errorf("k8s: decode pod-spec.json: %w", err)
	}
	if _, ok := spec["containers"]; !ok {
		return nil, fmt.Errorf("%w: pod-spec.json has no containers", ErrTemplateMissing)
	}
	return spec, nil
}

// Start creates one batch/v1.Job for the issue, with the operator's PodSpec
// overlaid by the dispatcher's per-issue command line and environment. The
// returned lock.Info carries the Job name in Match.
func (d *JobDispatcher) Start(ctx context.Context, issue agent.Issue, spec agent.StartSpec) (lock.Info, error) {
	if d.Template == nil {
		return lock.Info{}, errors.New("k8s: dispatcher has no PodSpec template")
	}
	jobName := SafeJobName("agentloop", d.LoopName,
		fmt.Sprintf("issue-%d", issue.Number),
		filepath.Base(filepath.Dir(spec.PromptPath)))
	// A gRPC worker's RunStore token is bound to this run and session, not
	// only to the issue (#1540). Checked before anything is staged.
	var annotations map[string]string
	if d.GRPC != nil {
		var err error
		annotations, err = workerRunAnnotations(spec)
		if err != nil {
			return lock.Info{}, err
		}
	}

	// Stage the loop's acpx-config next to the rendered prompt on the shared
	// volume so the worker can load it with --acpx-config. The worker Pod
	// only ever loads acpx-config through --acpx-config (issue #687 removed
	// the loop/ file tree and the --loop-dir fallback). See run-issue: "the
	// worker reads the acpx-config that the leader copied alongside the
	// prompt".
	acpxConfigPath, err := agent.WriteConfig(filepath.Dir(spec.PromptPath), spec.Config)
	if err != nil {
		return lock.Info{}, fmt.Errorf("k8s: stage acpx-config for worker: %w", err)
	}

	// Reject a run that still carries a retired agentloop-*-secrets Secret: the
	// old name injected the Secret both as env vars and as files, so a
	// file-shaped value like a kubeconfig also leaked as an env var the redact
	// allowlist does not scrub (issue #1185). Fail loudly with rename guidance
	// (metadata-only, so no secret value reaches the leader) rather than run
	// without its secrets.
	if err := checkNoLegacySecrets(ctx, d.Client, d.Namespace, d.LoopName, issue.Number); err != nil {
		return lock.Info{}, err
	}

	// The Job's hard deadline is the agent's own budget plus the very same
	// startup and wind-down allowance the leader's watchdog grants
	// (WatchdogGrace), plus watchdogHardKillLeadSecs so the two are ordered
	// rather than racing (issues #1200, #1327). Deriving both from WatchdogGrace
	// is what keeps them from drifting apart, which is exactly how #1327
	// happened: the deadline grew a devcontainer margin the watchdog never got.
	timeoutSecs := agentBudgetSecs(spec) + int64(d.WatchdogGrace()/time.Second) + watchdogHardKillLeadSecs
	in := d.podInput(acpxConfigPath, issue, spec)
	in.RunStoreTokenSecs = runStoreTokenSecs(timeoutSecs)
	podSpec, err := buildWorkerPodSpec(ctx, in)
	if err != nil {
		return lock.Info{}, err
	}
	if d.Devcontainer {
		d.warnUndeliveredFileSecrets(ctx, issue.Number)
	}
	ttl := int32(3600)
	backoff := int32(0)
	kind := spec.Kind
	if kind == "" {
		kind = agent.KindIssue
	}
	// The same labels go on the Job itself (so Adopt's labelSelector List can
	// find them after a leader rollover) and on the Pod template (so a kubectl
	// "-l app.kubernetes.io/name=agentloop-worker" selects worker Pods directly).
	// kindLabel splits the label-state-machine lane from the mention-answer
	// lane so Adopt does not write an answer-Job name into agent.lock
	// (issue #852).
	labels := map[string]string{
		"app.kubernetes.io/name":       "agentloop-worker",
		"app.kubernetes.io/managed-by": "agentloop",
		"agentloop.io/loop":            d.LoopName,
		"agentloop.io/issue":           strconv.Itoa(issue.Number),
		kindLabel:                      kind,
	}
	job := &Job{
		Metadata: ObjectMeta{Name: jobName, Namespace: d.Namespace, Labels: labels},
		Spec: JobSpec{
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &timeoutSecs,
			TTLSecondsAfterFinished: &ttl,
			Template: PodTemplateSpec{
				Metadata: ObjectMeta{Name: jobName, Labels: labels, Annotations: annotations},
				Spec:     podSpec,
			},
		},
	}
	if err := d.Client.CreateJob(ctx, d.Namespace, job); err != nil {
		return lock.Info{}, err
	}
	// Surface the Job name so an operator reading the leader log can jump
	// straight to `kubectl logs job/<name>` instead of guessing the SafeJobName
	// hash.
	slog.InfoContext(ctx, "dispatched worker job", "component", "k8s", "job", jobName, "loop", d.LoopName, "issue", issue.Number)
	return lock.Info{Match: jobName}, nil
}

// warnUndeliveredFileSecrets logs the "-files" Secrets a devcontainer worker
// for this issue will not get: buildWorkerPodSpec skips their volumes because
// envbuilder can't temp-remount a read-only Secret volume. Warning loudly keeps
// the drop from surfacing later as a confusing "file not found" inside the run
// (issue #1330); the fix is moving the keys to a -env Secret, or disabling
// devcontainer mode for the loop. A probe failure is not fatal — the run can
// still start with its -env Secrets; it is only noted.
func (d *JobDispatcher) warnUndeliveredFileSecrets(ctx context.Context, issueNumber int) {
	present, err := presentFileSecrets(ctx, d.Client, d.Namespace, d.LoopName, issueNumber)
	if err != nil {
		slog.WarnContext(ctx, "could not check for -files Secrets skipped in devcontainer mode",
			"component", "dispatcher", "loop", d.LoopName, "issue", issueNumber, "err", err)
		return
	}
	if len(present) == 0 {
		return
	}
	slog.WarnContext(ctx, "-files Secret(s) exist but are NOT delivered to a devcontainer worker (injectSecretVolume is skipped); move the keys to a -env Secret or disable devcontainer mode — issue #1330",
		"component", "dispatcher", "loop", d.LoopName, "issue", issueNumber, "secrets", present)
}

// Live reports whether the Job recorded in info is still running. A short
// in-memory cache shields the API server from watchStartup's tight poll loop
// without lying about the result for long: cached entries expire after
// PollInterval.
func (d *JobDispatcher) Live(info lock.Info) bool {
	if info.Match == "" {
		return false
	}
	if d.liveCache != nil {
		if v, ok := d.liveCache.get(info.Match, d.now()); ok {
			return v
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := d.Client.GetJob(ctx, d.Namespace, info.Match)
	if err != nil {
		if IsNotFound(err) {
			d.cacheLive(info.Match, false)
			return false
		}
		slog.ErrorContext(ctx, "job liveness check failed", "component", "k8s", "job", info.Match, "err", err)
		return false
	}
	live := !job.Status.Done() && job.Status.Failed == 0
	// A Job that has succeeded or failed is no longer live; everything else
	// (active Pods, pending scheduling, even Init phases) we treat as live so
	// finish() does not race to read output.json while the worker is still
	// writing it.
	//
	// The exception is a Pod the scheduler cannot place at all: that run is
	// not going to start on its own, and every minute it stays queued is a
	// minute off its own activeDeadlineSeconds. Reporting it as not-live hands
	// it to the loop runner now, which routes it back to the input queue as
	// capacity backpressure instead of letting it die of DeadlineExceeded
	// 30 minutes later (issue #1086).
	if live && d.queuedTooLong(ctx, info.Match) {
		live = false
	}
	d.cacheLive(info.Match, live)
	return live
}

// grace returns the effective unschedulable grace period.
func (d *JobDispatcher) grace() time.Duration {
	if d.UnschedulableGrace > 0 {
		return d.UnschedulableGrace
	}
	return UnschedulableGrace
}

// queuedTooLong reports whether jobName's Pod has been sitting
// PodScheduled=False (reason Unschedulable) for longer than the grace period.
//
// Errors and ambiguity resolve to false: a Pod we cannot read, or a condition
// without a parseable timestamp, must not cut a run short — the pre-existing
// DeadlineExceeded path still catches it, just later.
func (d *JobDispatcher) queuedTooLong(ctx context.Context, jobName string) bool {
	if d.scheduled[jobName] {
		return false
	}
	pods, err := d.Client.ListPodsForJob(ctx, d.Namespace, jobName)
	if err != nil || len(pods) == 0 {
		return false
	}
	for i := range pods {
		for _, c := range pods[i].Status.Conditions {
			if c.Type != "PodScheduled" {
				continue
			}
			if c.Status == "True" {
				if d.scheduled == nil {
					d.scheduled = map[string]bool{}
				}
				d.scheduled[jobName] = true
				return false
			}
			since, perr := time.Parse(time.RFC3339, c.LastTransitionTime)
			if perr != nil {
				return false
			}
			waited := d.now().Sub(since)
			if waited < d.grace() {
				return false
			}
			slog.WarnContext(ctx, "worker pod cannot be scheduled",
				"component", "k8s", "job", jobName, "loop", d.LoopName,
				"reason", c.Reason, "waited", waited.Round(time.Second),
				"message", c.Message)
			return true
		}
	}
	return false
}

// Adopt enumerates the live worker Jobs this dispatcher's loop owns and
// returns the lock.Info handle for each one, keyed by issue number. The
// loop runner calls it at the start of every tick so a freshly-elected
// leader Pod that inherits the repo-data PVC (which holds per-issue
// lockfiles, see KUBERNETES.md) can rewrite a missing or stale lockfile to
// point at the live Job — without this, the existing finish() pass would
// treat the Job as a dead lock and escalate the issue to NeedSupervisor
// while the worker is in fact still running (issue #222).
//
// Only live Jobs are returned (Active or pending). Terminated Jobs
// (Complete or Failed) are left to finish()'s existing isHeldLive →
// finishOne flow, which already reads output.json or classifies a startup
// failure correctly once the lockfile is consistent. A Job whose
// agentloop.io/issue label is missing or unparseable is logged and skipped
// — better to leave an oddly-labelled Job in place than to mis-attribute it
// to the wrong issue.
//
// Only Jobs on the label-state-machine lane (agentloop.io/kind=issue or a
// missing kind label, for rollout compatibility) are returned. The
// mention-answer lane owns its own answer.lock and is intentionally hidden
// from adoption so an answer-Job name is never written into an issue's
// agent.lock (issue #852).
func (d *JobDispatcher) Adopt(ctx context.Context) (map[int]lock.Info, error) {
	selector := "agentloop.io/loop=" + d.LoopName
	jobs, err := d.Client.ListJobs(ctx, d.Namespace, selector)
	if err != nil {
		return nil, fmt.Errorf("k8s: list worker jobs: %w", err)
	}
	out := map[int]lock.Info{}
	for _, j := range jobs {
		if j.Status.Done() || j.Status.Failed > 0 {
			continue
		}
		nStr := j.Metadata.Labels["agentloop.io/issue"]
		n, err := strconv.Atoi(nStr)
		if err != nil || n <= 0 {
			slog.WarnContext(ctx, "adopt: skipping job with a bad issue label", "component", "k8s", "job", j.Metadata.Name, "label", nStr)
			continue
		}
		kind := j.Metadata.Labels[kindLabel]
		if kind == "" {
			kind = agent.KindIssue
		}
		if kind != agent.KindIssue {
			slog.DebugContext(ctx, "adopt: skipping non-issue-lane job", "component", "k8s", "job", j.Metadata.Name, "kind", kind)
			continue
		}
		out[n] = lock.Info{Match: j.Metadata.Name}
	}
	return out, nil
}

// agentBudgetSecs is the agent's own run budget in whole seconds: the per-prompt
// override (StartSpec.TimeoutSecs) when set, so the Job's deadline matches what
// the prompt asked for, else the loop-wide acpx-config default, else 30 minutes.
// This is the budget the worker's in-Pod wind-down timer counts down, and the
// figure the leader's watchdog adds WatchdogGrace to. The nil-Config guard
// mirrors runissue.go's workerRunBudget, which computes the same thing on the
// worker side: the repo-chat lane can pass a nil Config and sets no
// TimeoutSecs, so both ends must fall through to the default rather than panic.
func agentBudgetSecs(spec agent.StartSpec) int64 {
	if secs := int64(spec.TimeoutSecs); secs > 0 {
		return secs
	}
	if spec.Config != nil {
		if secs := int64(spec.Config.Timeout); secs > 0 {
			return secs
		}
	}
	return int64(config.DefaultTimeout / time.Second)
}

// WatchdogGrace implements agent.Dispatcher. It reports the wall-clock a worker
// Pod may legitimately consume outside the agent's own budget, at both ends of
// the run:
//
//   - podStartupMarginSecs, plus devcontainerBuildMarginSecs when the image is
//     built inside the Pod, for everything between the leader recording the run
//     start and the agent process running. The agent's budget does not start
//     ticking until then, so the leader must not count it either — before
//     issue #1327 it did, and on a devcontainer repo the watchdog fired while
//     the worker was still minutes inside its own budget.
//   - workerTerminationGraceSecs for a PV-free worker's wind-down snapshot at
//     the far end (issue #1200), so the leader waits for the graceful exit it
//     is supposed to resume from instead of escalating on top of it.
//
// Start builds the Job's activeDeadlineSeconds from this same value, so the
// worker's wind-down, the leader's watchdog and the Kubernetes hard kill stay
// ordered by construction.
func (d *JobDispatcher) WatchdogGrace() time.Duration {
	// Placement + image pull. The placement term is the dispatcher's own
	// unschedulable grace: Live() calls a Pod that has been waiting that long
	// healthy rather than backpressured, so the watchdog must not meanwhile be
	// charging the same wait to the agent. Deriving it (rather than restating a
	// constant) keeps the two definitions of "still starting up" identical,
	// including when an operator raises UnschedulableGrace.
	secs := int64(d.grace()/time.Second) + imagePullMarginSecs
	if d.GRPC != nil {
		secs += workerTerminationGraceSecs
	}
	if d.Devcontainer {
		secs += devcontainerBuildMarginSecs
	}
	return time.Duration(secs) * time.Second
}

// Cleanup deletes the worker Job named in info.Match (and its Pods via the
// Background propagation policy). Called by the loop runner after finishOne
// has processed the run's outcome so a Failed/Complete Job does not sit in
// `kubectl get jobs` for the full ttlSecondsAfterFinished window (issue #430).
// A missing Job is not an error — the Job may already have been GC'd by the
// TTL controller, or finishOne may run twice on the same run after a leader
// rollover.
func (d *JobDispatcher) Cleanup(ctx context.Context, info lock.Info) error {
	if info.Match == "" {
		return nil
	}
	return d.Client.DeleteJob(ctx, d.Namespace, info.Match)
}

// Classify inspects the worker Job + its Pod to decide whether a finished run
// that produced no output failed before the agent could run (infra failure),
// was killed mid-run by the Job's activeDeadlineSeconds (mid-flight timeout),
// or failed after the agent ran (agent failure). The first two are reported
// with ok=true so the caller can route them through their own retry budgets;
// the third returns (StartFailure{}, false, nil) so the caller treats it as
// an agent failure.
//
// The signals we look at, in order, are:
//
//  1. The Pod's first container[0] state — Running or Terminated means the
//     agent started. If a matching Job Failed/DeadlineExceeded condition is
//     also present, the run was killed mid-flight (StartFailure.Timeout=true,
//     AgentStarted=true, issue #298). Otherwise this is NOT an infra failure
//     and the caller falls through to the existing agent-retry path.
//  2. container[0].state.Waiting.Reason ∈ {ImagePullBackOff, ErrImagePull,
//     CreateContainerConfigError, CreateContainerError, RegistryUnavailable}
//     — the container never started for a workload-config reason. Infra.
//  3. PodScheduled=False, reason=Unschedulable — the scheduler could not place
//     the Pod (out of resources, taint mismatch). Infra.
//  4. Phase=Failed, reason=Evicted — the kubelet evicted the Pod before/while
//     it ran. Infra (and re-creating the Job is likely to land on another
//     node).
//  5. The Pod has any InitContainer status with state.Waiting set to a known
//     mount-error reason — historically Kubernetes does not name the init
//     container Waiting; FailedMount surfaces only as Pod-level Events. We
//     check the Pod message for "FailedMount"/"MountVolume" as a fallback.
//  6. The Job is Failed with reason="DeadlineExceeded" AND no Pod ever had a
//     container reach Running/Terminated — the deadline expired while the
//     Pod was still pending. Infra (Timeout=false, AgentStarted=false).
//  7. Otherwise the Job's Pod was deleted or torn down before we could read
//     it (TTL too low, or the operator cleaned up) — we cannot classify, so
//     return (_,false,nil).
func (d *JobDispatcher) Classify(ctx context.Context, info lock.Info) (agent.StartFailure, bool, error) {
	if info.Match == "" {
		return agent.StartFailure{}, false, nil
	}
	pods, err := d.Client.ListPodsForJob(ctx, d.Namespace, info.Match)
	if err != nil && !IsNotFound(err) {
		return agent.StartFailure{}, false, err
	}

	// Pick the Pod with the most recent state we can read. There is at most
	// one because backoffLimit=0, but be defensive and accept any.
	var pod *Pod
	if len(pods) > 0 {
		pod = &pods[0]
	}

	if pod != nil {
		// Container[0] is the worker. If it ever reached Running or
		// Terminated, the agent started — not an infra start-failure. But
		// the Job may have killed it mid-run by activeDeadlineSeconds: look
		// at the Job condition before falling through.
		if started, sf := classifyContainerState(pod); started {
			// An OOM-killed worker (exit 137, reason OOMKilled) is a classified
			// failure the loop routes to its own bounded OOM handler — the same
			// inputs will just OOM again at the same memory limit — so surface it
			// as ok=true instead of letting it fall through to the agent-restart
			// budget as a generic non-zero exit (issue #1175).
			if sf.Reason == reasonOOMKilled {
				return sf, true, nil
			}
			if tf, ok, err := d.deadlineAfterStart(ctx, info.Match); err != nil {
				return agent.StartFailure{}, false, err
			} else if ok {
				return tf, true, nil
			}
			return sf, false, nil
		} else if sf.Reason != "" {
			return sf, true, nil
		}

		// Pod-level conditions: Unschedulable (PodScheduled=False).
		for _, c := range pod.Status.Conditions {
			if c.Type == "PodScheduled" && c.Status == "False" {
				return agent.StartFailure{
					Reason:  firstNonEmpty(c.Reason, "Unschedulable"),
					Message: firstNonEmpty(c.Message, "Pod could not be scheduled."),
				}, true, nil
			}
		}

		// Pod-level Failed/Evicted.
		if strings.EqualFold(pod.Status.Phase, "Failed") {
			reason := pod.Status.Reason
			if reason == "" {
				reason = "PodFailed"
			}
			return agent.StartFailure{
				Reason:  reason,
				Message: firstNonEmpty(pod.Status.Message, "Pod failed before the agent could run."),
			}, true, nil
		}

		// Init-container or volume-mount failures often surface in the
		// Pod-level message (the kubelet records "MountVolume.SetUp failed
		// for volume ...").
		if msg := pod.Status.Message; msg != "" {
			if strings.Contains(msg, "MountVolume") || strings.Contains(msg, "FailedMount") {
				return agent.StartFailure{Reason: "FailedMount", Message: msg}, true, nil
			}
		}
	}

	// No (usable) Pod, fall back to Job-level conditions. The Pod may have
	// been GC'd between Job completion and our query; the Job condition is
	// the strongest signal we still have.
	job, err := d.Client.GetJob(ctx, d.Namespace, info.Match)
	if err != nil {
		if IsNotFound(err) {
			return agent.StartFailure{}, false, nil
		}
		return agent.StartFailure{}, false, err
	}
	for _, c := range job.Status.Conditions {
		if c.Type != "Failed" || c.Status != "True" {
			continue
		}
		switch c.Reason {
		case "DeadlineExceeded":
			// If a Pod is still around and its container reached Running or
			// Terminated, classifyContainerState above would have returned
			// agentStarted=true. We only get here when no such Pod was
			// observed, so the deadline expired before the agent ran.
			return agent.StartFailure{
				Reason:  "DeadlineExceeded",
				Message: firstNonEmpty(c.Message, "Job exceeded its activeDeadlineSeconds before the worker started."),
			}, true, nil
		case "BackoffLimitExceeded":
			// backoffLimit=0 in our Jobs, so this fires on the very first
			// Pod failure. With no Pod available we cannot tell whether
			// the container ran — be conservative and treat as infra so
			// the issue is retried rather than escalated.
			return agent.StartFailure{
				Reason:  "BackoffLimitExceeded",
				Message: firstNonEmpty(c.Message, "Worker Pod failed and the Job's backoff limit was exceeded."),
			}, true, nil
		}
	}
	return agent.StartFailure{}, false, nil
}

// workerPodLogTailBytes bounds how many trailing bytes of the worker's
// container log we ask the API server for. 64 KiB is enough to fit a Python
// traceback or a shell stack without pulling multi-MB of debug spam from a
// runaway loop, and matches the runFailureTailBytes cap the Web UI already
// applies to stderr.
const workerPodLogTailBytes = 64 * 1024

// workerPodLogTailLines bounds how many trailing lines we ask the API server
// for, so we never stream a multi-MB devcontainer build log in full. It is set
// well above any expected failure epilogue: the crash line is the last line, so
// this only needs to comfortably exceed the noise between "build done" and the
// exec, then workerPodLogTailBytes trims the rest.
const workerPodLogTailLines = 4000

// Diagnostics captures the worker Pod's container log and any Pod-/Job-level
// Events for a finished run that produced no usable output. Both are best-
// effort: a missing Pod, a container still stuck in Waiting, or a Pod that has
// already been GC'd all return whatever partial information the API server
// still has, without surfacing a hard error. See issue #671.
func (d *JobDispatcher) Diagnostics(ctx context.Context, info lock.Info) (agent.WorkerDiagnostics, error) {
	if info.Match == "" {
		return agent.WorkerDiagnostics{}, nil
	}
	out := agent.WorkerDiagnostics{}
	pods, err := d.Client.ListPodsForJob(ctx, d.Namespace, info.Match)
	if err != nil && !IsNotFound(err) {
		return out, err
	}
	var pod *Pod
	if len(pods) > 0 {
		pod = &pods[0]
	}
	if pod != nil {
		out.PodName = pod.Metadata.Name
		if len(pod.Status.ContainerStatuses) > 0 {
			out.ContainerName = pod.Status.ContainerStatuses[0].Name
		}
		// The log endpoint only returns anything once the container has been
		// created — asking while it is still Waiting (ImagePullBackOff etc.)
		// returns 400 "container is waiting to start". Ask anyway when a
		// container name is available; treat 400/404 as "no log to fetch"
		// and fall through to Events.
		summary := summarizePodContainers(pod)
		if out.PodName != "" {
			logBytes, logErr := d.Client.GetPodLog(ctx, d.Namespace, out.PodName, out.ContainerName, workerPodLogTailLines, workerPodLogTailBytes)
			if logErr == nil {
				out.PodLog = logBytes
				out.PodLogTruncated = int64(len(logBytes)) >= workerPodLogTailBytes
			} else if !isBenignLogError(logErr) {
				// A genuine fetch failure (e.g. a 502 from the log proxy).
				// Record why the log is missing but keep going so Pod/Job
				// Events are still collected below; the RunStore
				// output.json/stderr remain the primary record.
				note := "worker container log could not be fetched: " + logErr.Error()
				if summary != "" {
					note += "\n\n" + summary
				}
				out.PodLogUnavailable = note
				slog.DebugContext(ctx, "worker pod-log fetch failed",
					"component", "worker-diagnostics", "pod", out.PodName, "err", logErr)
			}
			// If the main worker container yielded no log (e.g. failed during
			// init), try fetching init-container logs.
			if len(out.PodLog) == 0 {
				for _, ics := range pod.Status.InitContainerStatuses {
					if ics.Name != "" {
						initBytes, initErr := d.Client.GetPodLog(ctx, d.Namespace, out.PodName, ics.Name, workerPodLogTailLines, workerPodLogTailBytes)
						if initErr == nil && len(initBytes) > 0 {
							out.PodLog = append([]byte(fmt.Sprintf("[%s init-container log]\n", ics.Name)), initBytes...)
							out.PodLogTruncated = int64(len(out.PodLog)) >= workerPodLogTailBytes
							break
						}
					}
				}
			}
		}
	}
	// Union Pod and Job Events. A pending Pod's FailedScheduling / FailedMount
	// only shows up under the Pod's involvedObject; a Job that never scheduled
	// a Pod at all still has BackoffLimitExceeded / DeadlineExceeded events on
	// itself.
	events := d.collectEvents(ctx, out.PodName, info.Match)
	if len(events) > 0 {
		out.Events = events
	}
	return out, nil
}

// isBenignLogError reports whether err is one of the "no log to fetch"
// signals the pod-log endpoint returns while a container is still Waiting
// (400) or after the Pod has been GC'd (404). Callers fall through to
// Events instead of surfacing these as hard failures.
func isBenignLogError(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.Code == http.StatusBadRequest || ae.Code == http.StatusNotFound
}

// collectEvents formats the Pod's and Job's Events into one deduped slice of
// "<TIMESTAMP>  <TYPE>  <REASON>  <MESSAGE> (xN)" lines, ordered newest last so
// a tail-oriented reader sees the most recent event at the bottom. Errors from
// the API server are swallowed: partial diagnostics beat zero diagnostics.
func (d *JobDispatcher) collectEvents(ctx context.Context, podName, jobName string) []string {
	var raw []Event
	if podName != "" {
		if evs, err := d.Client.ListEventsFor(ctx, d.Namespace, podName, "Pod"); err == nil {
			raw = append(raw, evs...)
		}
	}
	if jobName != "" {
		if evs, err := d.Client.ListEventsFor(ctx, d.Namespace, jobName, "Job"); err == nil {
			raw = append(raw, evs...)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	// Dedupe by (reason, message); the API server may return the same event
	// twice when a repeating condition has both a first and last timestamp.
	type key struct{ reason, message string }
	seen := map[key]int{}
	lines := make([]string, 0, len(raw))
	for _, e := range raw {
		k := key{e.Reason, e.Message}
		if idx, ok := seen[k]; ok {
			// Bump the count on the already-formatted line so a repeating
			// event surfaces as "(xN)" without appearing twice.
			lines[idx] = formatEventLine(e)
			continue
		}
		seen[k] = len(lines)
		lines = append(lines, formatEventLine(e))
	}
	return lines
}

// formatEventLine renders one Event as
// "<TIMESTAMP>  <TYPE>  <REASON>  <MESSAGE> (xN)". An empty timestamp field is
// rendered as "-" so the columns still line up; Count is omitted when 1.
func formatEventLine(e Event) string {
	ts := e.LastTimestamp
	if ts == "" {
		ts = e.FirstTimestamp
	}
	if ts == "" {
		ts = "-"
	}
	line := fmt.Sprintf("%s  %s  %s  %s", ts, e.Type, e.Reason, e.Message)
	if e.Count > 1 {
		line += fmt.Sprintf(" (x%d)", e.Count)
	}
	return line
}

// deadlineAfterStart returns a Timeout-shaped StartFailure when the Job named
// jobName carries a Failed/DeadlineExceeded condition. The caller has already
// confirmed via the Pod that the container reached Running/Terminated, so a
// matching Job condition means the agent was killed mid-flight by the Job's
// activeDeadlineSeconds (SIGTERM after the deadline elapsed). Returns
// (_, false, nil) when no such condition is present.
func (d *JobDispatcher) deadlineAfterStart(ctx context.Context, jobName string) (agent.StartFailure, bool, error) {
	job, err := d.Client.GetJob(ctx, d.Namespace, jobName)
	if err != nil {
		if IsNotFound(err) {
			return agent.StartFailure{}, false, nil
		}
		return agent.StartFailure{}, false, err
	}
	for _, c := range job.Status.Conditions {
		if c.Type != "Failed" || c.Status != "True" {
			continue
		}
		if c.Reason == "DeadlineExceeded" {
			return agent.StartFailure{
				Reason:       "DeadlineExceeded",
				Message:      firstNonEmpty(c.Message, "Worker exceeded the Job's activeDeadlineSeconds and was terminated mid-run."),
				AgentStarted: true,
				Timeout:      true,
			}, true, nil
		}
	}
	return agent.StartFailure{}, false, nil
}

// reasonOOMKilled is the container Terminated.Reason the kubelet stamps on a
// worker the kernel OOM-killed (exit 137). Classify surfaces it as a signalled
// failure so the loop routes it to its own bounded OOM handler (issue #1175).
const reasonOOMKilled = "OOMKilled"

// transientWaitingReason reports whether a container Waiting.Reason is a normal
// in-progress state rather than a fatal one. An init container pulling a large
// image or building a devcontainer sits in "ContainerCreating" (and, before it
// is picked up, "PodInitializing") for as long as that takes — neither is a
// failure. Excluding them matters because classifyContainerState is now called
// against a still-live Pod by the watchdog's fast-fail (issue #746 follow-up),
// not only against a terminal Pod: without this, a slow-but-legitimate init
// pull that outlasts PendingInfraTimeout would be misread as an infra failure
// and a healthy run killed. It is a no-op for the terminal finish() path — a
// finished Pod is never in either state.
func transientWaitingReason(reason string) bool {
	switch reason {
	case "PodInitializing", "ContainerCreating":
		return true
	default:
		return false
	}
}

// classifyContainerState inspects pod.Status.InitContainerStatuses and
// pod.Status.ContainerStatuses and reports whether the worker container ever
// reached Running/Terminated (agentStarted) and, when it has not, what
// init or waiting/terminated reason we should surface as the infra failure.
func classifyContainerState(pod *Pod) (agentStarted bool, sf agent.StartFailure) {
	if pod == nil {
		return false, agent.StartFailure{}
	}
	// Init containers run first and sequentially. If any init container failed or
	// is blocked waiting, the worker never started.
	for _, ic := range pod.Status.InitContainerStatuses {
		if ic.State.Terminated != nil && ic.State.Terminated.ExitCode != 0 {
			name := firstNonEmpty(ic.Name, "init")
			msg := ic.State.Terminated.Message
			if msg == "" {
				msg = fmt.Sprintf("Init container %q failed with exit code %d.", name, ic.State.Terminated.ExitCode)
			} else {
				msg = fmt.Sprintf("Init container %q failed (exit %d): %s", name, ic.State.Terminated.ExitCode, msg)
			}
			return false, agent.StartFailure{
				Reason:  firstNonEmpty(ic.State.Terminated.Reason, "InitContainerFailed"),
				Message: msg,
			}
		}
		if ic.State.Waiting != nil && ic.State.Waiting.Reason != "" && !transientWaitingReason(ic.State.Waiting.Reason) {
			name := firstNonEmpty(ic.Name, "init")
			return false, agent.StartFailure{
				Reason:  ic.State.Waiting.Reason,
				Message: fmt.Sprintf("Init container %q waiting: %s", name, firstNonEmpty(ic.State.Waiting.Message, ic.State.Waiting.Reason)),
			}
		}
	}
	if len(pod.Status.ContainerStatuses) == 0 {
		return false, agent.StartFailure{}
	}
	c := pod.Status.ContainerStatuses[0]
	if c.State.Waiting != nil {
		switch c.State.Waiting.Reason {
		case "ImagePullBackOff", "ErrImagePull", "RegistryUnavailable":
			return false, agent.StartFailure{
				Reason:  c.State.Waiting.Reason,
				Message: firstNonEmpty(c.State.Waiting.Message, "Worker container image could not be pulled."),
			}
		case "CreateContainerConfigError", "CreateContainerError", "InvalidImageName":
			return false, agent.StartFailure{
				Reason:  c.State.Waiting.Reason,
				Message: firstNonEmpty(c.State.Waiting.Message, "Worker container could not be created."),
			}
		case "CrashLoopBackOff":
			return false, agent.StartFailure{
				Reason:  c.State.Waiting.Reason,
				Message: firstNonEmpty(c.State.Waiting.Message, "Worker container is crashing repeatedly."),
			}
		}
	}
	if c.State.Terminated != nil {
		if c.State.Terminated.ExitCode != 0 {
			name := firstNonEmpty(c.Name, "worker")
			msg := c.State.Terminated.Message
			reason := firstNonEmpty(c.State.Terminated.Reason, "ContainerFailed")
			if strings.Contains(msg, "no Dockerfile or devcontainer.json found") {
				reason = "MissingDevcontainerConfig"
				msg = "Repository is configured with devcontainer mode, but no .devcontainer/devcontainer.json or Dockerfile was found in the repository."
			} else if msg == "" {
				msg = fmt.Sprintf("Worker container %q terminated with exit code %d.", name, c.State.Terminated.ExitCode)
			} else {
				msg = fmt.Sprintf("Worker container %q terminated with exit code %d: %s", name, c.State.Terminated.ExitCode, msg)
			}
			return true, agent.StartFailure{
				Reason:       reason,
				Message:      msg,
				AgentStarted: true,
			}
		}
		return true, agent.StartFailure{}
	}
	if c.State.Running != nil {
		return true, agent.StartFailure{}
	}
	return false, agent.StartFailure{}
}

// summarizePodContainers formats the phase, init containers, and containers
// from a Pod's status into a human-readable diagnostic text block.
func summarizePodContainers(pod *Pod) string {
	if pod == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("Pod Container Statuses:\n")
	if len(pod.Status.InitContainerStatuses) > 0 {
		b.WriteString("  Init Containers:\n")
		for _, ic := range pod.Status.InitContainerStatuses {
			b.WriteString(formatContainerStatusLine(ic))
		}
	}
	if len(pod.Status.ContainerStatuses) > 0 {
		b.WriteString("  Containers:\n")
		for _, c := range pod.Status.ContainerStatuses {
			b.WriteString(formatContainerStatusLine(c))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatContainerStatusLine(cs ContainerStatus) string {
	name := cs.Name
	if name == "" {
		name = "unknown"
	}
	if cs.State.Running != nil {
		return fmt.Sprintf("    - %s: Running\n", name)
	}
	if cs.State.Terminated != nil {
		t := cs.State.Terminated
		reason := firstNonEmpty(t.Reason, "Terminated")
		msg := t.Message
		if msg != "" {
			return fmt.Sprintf("    - %s: %s (exit %d: %s)\n", name, reason, t.ExitCode, msg)
		}
		return fmt.Sprintf("    - %s: %s (exit %d)\n", name, reason, t.ExitCode)
	}
	if cs.State.Waiting != nil {
		w := cs.State.Waiting
		reason := firstNonEmpty(w.Reason, "Waiting")
		msg := w.Message
		if msg != "" {
			return fmt.Sprintf("    - %s: %s (%s)\n", name, reason, msg)
		}
		return fmt.Sprintf("    - %s: %s\n", name, reason)
	}
	return fmt.Sprintf("    - %s: Unknown state\n", name)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (d *JobDispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *JobDispatcher) cacheLive(name string, v bool) {
	if d.liveCache == nil {
		return
	}
	d.liveCache.put(name, v, d.now().Add(d.PollInterval))
}

// overlayPlain returns a copy of base with the first container's command +
// args set to run's main process (for a worker: "agentloop run-issue …") and
// run's env added. When workerImage is non-empty it also replaces
// container[0].image (the per-loop override); otherwise the template's image
// is kept, else the daemon's. Everything else (volumes, securityContext,
// resources, env_from, imagePullSecrets, …) is left untouched so the
// operator's PodSpec is the source of truth.
func overlayPlain(base PodSpec, workerImage, defaultImage string, run podRun) PodSpec {
	// Defensive deep-copy via JSON: a shared map would let two concurrent
	// Start() calls scribble each other's worker arguments.
	clone, err := deepCopyPodSpec(base)
	if err != nil {
		// A round-trip can fail only if the operator put something un-JSON-able
		// in the template — at that point falling back to the original is
		// safer than failing the dispatch, even if it means a race risk we'll
		// catch in tests.
		clone = base
	}
	containers, _ := clone["containers"].([]any)
	if len(containers) == 0 {
		return clone
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return clone
	}
	// Precedence: the loop's per-repo WorkerImage, else whatever the template
	// pinned, else the image this daemon runs. The last case is what lets the
	// template omit `image` entirely (#476).
	if workerImage != "" {
		c0["image"] = workerImage
	} else if img, _ := c0["image"].(string); img == "" && defaultImage != "" {
		c0["image"] = defaultImage
	}
	c0["command"] = []string{run.Argv[0]}
	c0["args"] = run.Argv[1:]
	if _, set := c0["terminationMessagePolicy"]; !set {
		c0["terminationMessagePolicy"] = "FallbackToLogsOnError"
	}
	if initContainers, ok := clone["initContainers"].([]any); ok {
		for _, icRaw := range initContainers {
			if ic, ok := icRaw.(map[string]any); ok {
				if _, set := ic["terminationMessagePolicy"]; !set {
					ic["terminationMessagePolicy"] = "FallbackToLogsOnError"
				}
				// Init containers that name no image inherit the daemon's, same
				// as container[0]. They exist to copy the agentloop binary and
				// prep /data, so they want exactly this image (#476).
				if img, _ := ic["image"].(string); img == "" && defaultImage != "" {
					ic["image"] = defaultImage
				}
			}
		}
	}
	envs, _ := c0["env"].([]any)
	c0["env"] = append(envs, run.Env...)
	ensurePrepDataDirs(clone, run.Spec)
	containers[0] = c0
	clone["containers"] = containers
	return clone
}

// devcontainerImages are the images and registry settings of a devcontainer
// Pod (see overlayDevcontainer).
type devcontainerImages struct {
	// Envbuilder is the coder/envbuilder image that builds the devcontainer.
	Envbuilder string
	// Fallback becomes ENVBUILDER_FALLBACK_IMAGE (a repo without .devcontainer/).
	Fallback string
	// Default is the image of containers that name none (the daemon's own).
	Default string
	// CacheRepo is the envbuilder layer-cache repo; empty disables the cache.
	CacheRepo string
	// CacheSecret is the dockerconfigjson Secret for CacheRepo; empty means
	// ghcr-pull.
	CacheSecret string
	// Prebuilt, when set, is a prebuilt image of this devcontainer to run
	// instead of building it.
	Prebuilt string
}

func (img devcontainerImages) cacheSecret() string {
	if img.CacheSecret != "" {
		return img.CacheSecret
	}
	return ghcrPullSecretName
}

// addImagePullSecret adds name to spec's imagePullSecrets unless present.
func addImagePullSecret(spec PodSpec, name string) {
	list, _ := spec["imagePullSecrets"].([]any)
	for _, raw := range list {
		if ref, _ := raw.(map[string]any); ref != nil && ref["name"] == name {
			return
		}
	}
	spec["imagePullSecrets"] = append(list, map[string]any{"name": name})
}

// prebuiltEnvbuilderBinary is where envbuilder puts itself in every image it
// pushes (ENVBUILDER_PUSH_IMAGE), so the image can be run without a rebuild.
const prebuiltEnvbuilderBinary = "/.envbuilder/bin/envbuilder"

// overlayDevcontainer is the devcontainer-mode counterpart of overlayPlain.
// Instead of running run's main process directly, it turns container[0] into
// coder/envbuilder: envbuilder reads
// <CloneDir>/.devcontainer/devcontainer.json, builds it in-cluster (daemonless,
// kaniko-style) into the container's own root filesystem, then execs run's
// main process inside the built environment. The agentloop binary, mounted
// from a shared emptyDir by the init-container, survives the build (mounted
// volumes are not part of the built rootfs) and runs as before.
//
// Two envbuilder facts drive the wiring (both verified on a live cluster):
//   - envbuilder must run as root to lay the built image down over "/", so the
//     worker container's securityContext is forced to runAsUser 0.
//   - envbuilder overrides HOME to the build user's home (e.g. /root), so the
//     init script re-exports the operator's HOME (read from the template) before
//     exec'ing the worker — agent auth (claude/acpx) depends on it. All other
//     env vars (XDG_CACHE_HOME, Secret envFrom, …) pass through unchanged.
//
// fallbackImage, when set, becomes ENVBUILDER_FALLBACK_IMAGE so a repo with no
// .devcontainer/ still produces a usable worker.
//
// img.CacheRepo, when set, enables the envbuilder layer cache (issue #1189):
// built layers are pushed to the repo (ENVBUILDER_CACHE_REPO +
// ENVBUILDER_PUSH_IMAGE) so the next run with a content-identical
// .devcontainer pulls cached layers instead of rebuilding from scratch.
// Push/pull auth comes from the img.CacheSecret dockerconfigjson Secret, wired
// via DOCKER_CONFIG on the writable /data volume (see the
// envbuilder-docker-config init container below) rather than a Secret file
// mount, which envbuilder's temp-remount of "/" breaks on (#1187).
//
// img.Prebuilt, when set, is an image envbuilder built and pushed earlier for
// this exact devcontainer (prebuild.go, #1516 A3). The container then runs
// that image with the envbuilder binary it carries as entrypoint: envbuilder
// finds its marker file, skips the build, and runs the lifecycle scripts and
// the init script as usual. No layer cache and no cache credential are needed.
func overlayDevcontainer(ctx context.Context, base PodSpec, img devcontainerImages, run podRun) PodSpec {
	clone, err := deepCopyPodSpec(base)
	if err != nil {
		clone = base
	}
	containers, _ := clone["containers"].([]any)
	if len(containers) == 0 {
		return clone
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return clone
	}
	// #1187 stopped the dispatcher from INJECTING read-only Secret mounts here,
	// but mounts the job template declares on containers[0] reach envbuilder
	// untouched — and envbuilder rebuilds "/" and temp-remounts everything it
	// finds, which fails on a read-only mount. Drop those too (#1405).
	volumes, _ := clone["volumes"].([]any)
	stripReadOnlyMountsForDevcontainer(ctx, c0, volumes, run.Issue)

	// The image for the helper init containers below. The template may pin it;
	// otherwise use the image this daemon runs (#476). The previous hardcoded
	// "ghcr.io/guettli/agentloop:latest" fallback was both an extra copy of the
	// ref and UNPINNED -- a devcontainer run could silently use a different build
	// than the daemon dispatching it.
	templateImage, _ := c0["image"].(string)
	if templateImage == "" {
		templateImage = img.Default
	}
	home := envValue(c0["env"], "HOME")
	delete(c0, "command")
	delete(c0, "args")
	cacheRepo := img.CacheRepo
	if img.Prebuilt != "" {
		c0["image"] = img.Prebuilt
		c0["command"] = []string{prebuiltEnvbuilderBinary}
		cacheRepo = ""
		// The prebuilt image lives in the (private) cache repo: let the
		// kubelet pull it with the cache Secret. imagePullSecrets never reach
		// a container, so this hands no credential to the Pod.
		addImagePullSecret(clone, img.cacheSecret())
	} else {
		// envbuilder is the image entrypoint; a command/args overlay would
		// replace it and skip the build, so neither is set.
		c0["image"] = img.Envbuilder
	}
	// The build writes the rootfs over "/", which requires root.
	c0["securityContext"] = map[string]any{"runAsUser": int64(0)}

	// The init script runs as `/bin/sh -c <script>` inside the built image.
	var script strings.Builder
	if home != "" {
		script.WriteString("export HOME=" + shellQuote(home) + "; ")
	}
	script.WriteString("exec " + shellJoin(run.Argv))

	envs, _ := c0["env"].([]any)
	envs = append(envs, run.Env...)
	envs = append(envs,
		envVar("ENVBUILDER_WORKSPACE_FOLDER", run.Spec.CloneDir),
		envVar("ENVBUILDER_INIT_COMMAND", "/bin/sh"),
		envVar("ENVBUILDER_INIT_SCRIPT", script.String()),
	)
	if img.Fallback != "" {
		envs = append(envs, envVar("ENVBUILDER_FALLBACK_IMAGE", img.Fallback))
	}
	if cacheRepo != "" {
		// CACHE_REPO + PUSH_IMAGE is the layer-reuse pattern for our single-pod
		// "envbuilder is the entrypoint" model: envbuilder pulls warm layers from
		// the repo and pushes freshly-built ones back for the next run. (The
		// GET_CACHED_IMAGE probe pattern is for an outer runner and does not fit.)
		// CACHE_TTL_DAYS is left unset (envbuilder default) for the first cut.
		//
		// Push/pull auth reuses the ghcr-pull dockerconfig. It reaches envbuilder
		// via DOCKER_CONFIG pointing at a dir on the writable /data volume that the
		// envbuilder-docker-config init container materialises from the Secret —
		// NOT ENVBUILDER_DOCKER_CONFIG_BASE64 (envbuilder base64-decodes that, but
		// a Secret key surfaces already-decoded, so it would fail "decode docker
		// config") and NOT a Secret file mount on this container (envbuilder
		// temp-remounts "/" and dies on read-only Secret volumes, #1187). See
		// issue #1189.
		envs = append(envs,
			envVar("ENVBUILDER_CACHE_REPO", cacheRepo),
			envVar("ENVBUILDER_PUSH_IMAGE", "true"),
			// Fail the run if the cache push fails, instead of envbuilder's
			// default of logging "⚠️ Failed to push image!" and carrying on. A
			// swallowed push failure disables the layer cache silently and taxes
			// every later run with a full rebuild — the exact failure mode that
			// went unnoticed for weeks (DENIED: create_package). A broken cache
			// credential must surface as a red run, not a warning in a log nobody
			// reads. envbuilder pushes before it execs the agent, so this aborts
			// before the agent starts rather than after wasted work.
			envVar("ENVBUILDER_EXIT_ON_PUSH_FAILURE", "true"),
			envVar("DOCKER_CONFIG", envbuilderDockerConfigDir),
		)
	}
	c0["env"] = envs
	if _, set := c0["terminationMessagePolicy"]; !set {
		c0["terminationMessagePolicy"] = "FallbackToLogsOnError"
	}
	if grpc := run.Clone; grpc != nil {
		branch := shellQuote(grpc.HeadBranch)
		prefix := ""
		if run.CloneBranchEnv != "" {
			// branch=${VAR:-'main'} then "$branch": an assignment removes the
			// default's quotes (inside "${...}" they would stay), and the
			// variable's value is never re-parsed, so a claim's branch cannot
			// inject a command.
			prefix = fmt.Sprintf("branch=${%s:-%s} && ", run.CloneBranchEnv, shellQuote(grpc.HeadBranch))
			branch = `"$branch"`
		}
		cloneCmd := fmt.Sprintf("git clone --branch %s -- %s %s",
			branch,
			shellQuote(grpc.RepoURL),
			shellQuote(run.Spec.CloneDir),
		)
		if grpc.CredentialHelper != "" {
			cloneCmd = fmt.Sprintf("git -c credential.helper= -c credential.helper=%s clone --branch %s -- %s %s",
				shellQuote(grpc.CredentialHelper),
				branch,
				shellQuote(grpc.RepoURL),
				shellQuote(run.Spec.CloneDir),
			)
		}
		if run.CloneBranchEnv != "" {
			// A workspace claim may carry the daemon's git proxy URL and a
			// short-lived token for it (#1516 B3): clone through the proxy
			// (which can read private repos) and point origin back at the
			// forge, where the developer pushes with their own credentials.
			// The token goes in via GIT_CONFIG_* for this one command, so it
			// is neither in argv nor in .git/config. A failed proxy clone
			// (the token lasts an hour; a Pod recreated later still has it)
			// falls back to the direct clone, which works for public repos.
			dir := shellQuote(run.Spec.CloneDir)
			viaProxy := fmt.Sprintf(`GIT_TERMINAL_PROMPT=0 GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0="Authorization: Bearer $%s" `+
				`git -c credential.helper= clone --branch "$branch" -- "$%s" %s && git -C %s remote set-url origin %s`,
				WorkspaceGitTokenEnv, WorkspaceGitURLEnv, dir, dir, shellQuote(grpc.RepoURL))
			cloneCmd = fmt.Sprintf(`if [ -n "${%s:-}" ] && { %s; }; then :; else rm -rf %s && %s; fi`, WorkspaceGitURLEnv, viaProxy, dir, cloneCmd)
		}
		cloneCmd = prefix + cloneCmd
		if run.CloneCommit != "" {
			// Build exactly the commit the caller keyed the build on, not
			// whatever the branch points at by the time this Pod starts.
			cloneCmd += fmt.Sprintf(" && git -C %s checkout -q --detach %s",
				shellQuote(run.Spec.CloneDir), shellQuote(run.CloneCommit))
		}
		if run.CloneBranchEnv != "" {
			// A workspace's checkout lives on a PVC and outlives its Pod
			// (#1551): a new Pod (resume, eviction) keeps it, unpushed work
			// included, instead of cloning again (which would rm -rf it once
			// the clone token has expired). The marker is written only after a
			// complete clone, so a clone killed halfway is retried.
			marker := shellQuote(run.Spec.CloneDir + "/.git/" + workspaceCloneMarker)
			cloneCmd = fmt.Sprintf(`if [ -f %s ]; then echo "agentloop: keeping the existing checkout in %s" >&2; else %s && touch %s; fi`,
				marker, run.Spec.CloneDir, cloneCmd, marker)
		}
		cloneImage := templateImage
		if cloneImage == "" {
			// Nothing pinned it and self-resolution failed; keep the historical
			// literal so dispatch still works rather than emitting a Pod with an
			// empty image.
			cloneImage = "ghcr.io/guettli/agentloop:latest"
		}
		cloneInit := map[string]any{
			"name":  "clone-repo",
			"image": cloneImage,
			"command": []string{
				"sh",
				"-c",
				cloneCmd,
			},
			"volumeMounts": []any{
				map[string]any{"name": "data", "mountPath": "/data"},
				map[string]any{"name": "bin", "mountPath": "/agentloop-bin"},
			},
			"terminationMessagePolicy": "FallbackToLogsOnError",
		}
		// Its forge credentials (envFrom and the forge-token env vars) are
		// copied from the worker container by shareCloneCredentials, after
		// buildPodSpec has added the "-env" Secrets.
		initContainers, _ := clone["initContainers"].([]any)
		initContainers = append(initContainers, cloneInit)
		clone["initContainers"] = initContainers
	}
	if cacheRepo != "" {
		// Materialise the ghcr-pull dockerconfig onto the writable /data volume so
		// the worker's DOCKER_CONFIG (set above) authenticates envbuilder's cache
		// push/pull. The Secret reaches only this init container — as an env var,
		// never a file mount on the envbuilder container — so #1187's temp-remount
		// of a read-only Secret volume can't happen.
		dockerConfigImage := templateImage
		if dockerConfigImage == "" {
			dockerConfigImage = "ghcr.io/guettli/agentloop:latest"
		}
		dockerConfigInit := map[string]any{
			"name":  "envbuilder-docker-config",
			"image": dockerConfigImage,
			"command": []string{
				"sh",
				"-c",
				fmt.Sprintf("mkdir -p %s && printf '%%s' \"$DOCKERCONFIGJSON\" > %s/config.json",
					shellQuote(envbuilderDockerConfigDir), shellQuote(envbuilderDockerConfigDir)),
			},
			"env": []any{
				envVarSecretKeyRef("DOCKERCONFIGJSON", img.cacheSecret(), ".dockerconfigjson"),
			},
			"volumeMounts": []any{
				map[string]any{"name": "data", "mountPath": "/data"},
			},
			"terminationMessagePolicy": "FallbackToLogsOnError",
		}
		initContainers, _ := clone["initContainers"].([]any)
		initContainers = append(initContainers, dockerConfigInit)
		clone["initContainers"] = initContainers
	}
	if initContainers, ok := clone["initContainers"].([]any); ok {
		for _, icRaw := range initContainers {
			if ic, ok := icRaw.(map[string]any); ok {
				if _, set := ic["terminationMessagePolicy"]; !set {
					ic["terminationMessagePolicy"] = "FallbackToLogsOnError"
				}
				// Init containers that name no image inherit the daemon's, same
				// as container[0]. They exist to copy the agentloop binary and
				// prep /data, so they want exactly this image (#476).
				if name, _ := ic["image"].(string); name == "" && img.Default != "" {
					ic["image"] = img.Default
				}
			}
		}
	}
	ensurePrepDataDirs(clone, run.Spec)
	containers[0] = c0
	clone["containers"] = containers
	return clone
}

// ensurePrepDataDirs updates the prep-data init container (if present in the template)
// to pre-create the workspace and prompt/output parent directories on the emptyDir /data
// volume with open permissions (chmod -R 777) before the worker or envbuilder runs.
func ensurePrepDataDirs(clone PodSpec, spec agent.StartSpec) {
	initContainers, ok := clone["initContainers"].([]any)
	if !ok {
		return
	}
	for _, icRaw := range initContainers {
		ic, ok := icRaw.(map[string]any)
		if !ok || ic["name"] != "prep-data" {
			continue
		}
		dirs := []string{
			"/data/home",
			"/data/cache",
			"/data/bin",
			"/data/agentloop",
			spec.CloneDir,
			filepath.Dir(spec.CloneDir),
			filepath.Dir(spec.PromptPath),
			filepath.Dir(spec.OutputPath),
		}
		var dirArgs []string
		for _, d := range dirs {
			if d != "" && strings.HasPrefix(d, "/data") {
				dirArgs = append(dirArgs, d)
			}
		}
		if len(dirArgs) > 0 {
			ic["command"] = []string{
				"sh",
				"-c",
				fmt.Sprintf("mkdir -p %s && chmod -R 777 /data/agentloop", strings.Join(dirArgs, " ")),
			}
		}
	}
}

// envbuilderImage returns the configured envbuilder image or the pinned default.
func (d *JobDispatcher) envbuilderImage() string {
	if d.EnvbuilderImage != "" {
		return d.EnvbuilderImage
	}
	return DefaultEnvbuilderImage
}

// envbuilderCacheRepo returns the configured envbuilder layer-cache repo or the
// shared default. Non-empty enables the layer cache in overlayDevcontainer.
func (d *JobDispatcher) envbuilderCacheRepo() string {
	if d.EnvbuilderCacheRepo != "" {
		return d.EnvbuilderCacheRepo
	}
	return DefaultEnvbuilderCacheRepo
}

// runIssueArgs is the shared "run-issue" argument vector for both worker modes.
// When acpxConfigPath is non-empty it appends --acpx-config so the worker can
// load the loop's acpx-config staged on the shared volume (issue #687 removed
// the --loop-dir fallback; the config DB is the sole source of truth).
func runIssueArgs(issue agent.Issue, spec agent.StartSpec, acpxConfigPath string, grpc *GRPCWorkerConfig) []string {
	args := []string{
		"run-issue",
		"--issue", strconv.Itoa(issue.Number),
		"--session", spec.Session,
		"--clone-dir", spec.CloneDir,
		"--prompt", spec.PromptPath,
		"--output", spec.OutputPath,
		"--stderr", spec.StderrPath,
	}
	// Per-repo capability probes workerPreflight runs on the fresh clone before
	// the agent (StartSpec.PreflightCommands, set at the loop's dispatch
	// chokepoint from config). One --preflight-cmd per command.
	for _, c := range spec.PreflightCommands {
		args = append(args, "--preflight-cmd", c)
	}
	if grpc != nil {
		// PV-free worker: it fetches the prompt + acpx-config from the RunStore
		// (so no --acpx-config path) and clones the repo itself. RUNSTORE_ENDPOINT
		// / RUNSTORE_TOKEN_FILE arrive via env (runstoreEnv).
		return append(args,
			"--repo-url", grpc.RepoURL,
			"--head-branch", grpc.HeadBranch,
			"--git-credential-helper", grpc.CredentialHelper,
		)
	}
	if acpxConfigPath != "" {
		args = append(args, "--acpx-config", acpxConfigPath)
	}
	return args
}

// runstoreEnv is the env a PV-free worker needs to reach the leader's RunStore:
// the endpoint and the file holding its Pod-bound token (injectRunStoreToken).
func runstoreEnv(grpc *GRPCWorkerConfig) []any {
	env := []any{
		envVar("RUNSTORE_ENDPOINT", grpc.Endpoint),
		envVar("RUNSTORE_TOKEN_FILE", RunStoreTokenFile),
	}
	if grpc.ModelProxyURL != "" {
		env = append(env, envVar(ModelProxyURLEnv, grpc.ModelProxyURL))
	}
	return env
}

// ModelProxyURLEnv tells a worker to send its model requests to the daemon's
// model proxy (#1585), authenticated with its Pod-bound RunStore token.
const ModelProxyURLEnv = "AGENTLOOP_MODEL_PROXY_URL"

// issueEnv is the per-issue env every worker gets, in PodSpec map form.
func issueEnv(issue agent.Issue) []any {
	return []any{
		envVar("AGENTLOOP_ISSUE_NUMBER", strconv.Itoa(issue.Number)),
		envVar("AGENTLOOP_ISSUE_TITLE", issue.Title),
		envVar("AGENTLOOP_ISSUE_URL", issue.URL),
	}
}

func envVar(name, value string) map[string]any {
	return map[string]any{"name": name, "value": value}
}

// envVarSecretKeyRef builds a PodSpec env entry sourced from a Secret key via
// valueFrom.secretKeyRef, so the value never passes through the config DB or the
// leader (mirrors the envFrom Secret wiring in secrets.go).
func envVarSecretKeyRef(name, secretName, key string) map[string]any {
	return map[string]any{
		"name": name,
		"valueFrom": map[string]any{
			"secretKeyRef": map[string]any{"name": secretName, "key": key},
		},
	}
}

// envValue returns the value of the named entry in a PodSpec env list ([]any of
// {name,value} maps), or "" if absent.
func envValue(env any, name string) string {
	list, _ := env.([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		if m["name"] == name {
			v, _ := m["value"].(string)
			return v
		}
	}
	return ""
}

// shellQuote single-quotes s for safe inclusion in a /bin/sh command.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellJoin shell-quotes each argument and joins them with spaces.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// deepCopyPodSpec round-trips the map through JSON so the dispatcher gets a
// fully independent copy.
func deepCopyPodSpec(in PodSpec) (PodSpec, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out PodSpec
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// liveCache memoises Live() lookups so a tight watchStartup poll loop does
// not generate one API request per iteration. Each entry has its own
// expiry timestamp.
type liveCache struct {
	entries map[string]liveCacheEntry
}

type liveCacheEntry struct {
	live    bool
	expires time.Time
}

func newLiveCache() *liveCache {
	return &liveCache{entries: map[string]liveCacheEntry{}}
}

func (c *liveCache) get(key string, now time.Time) (bool, bool) {
	e, ok := c.entries[key]
	if !ok {
		return false, false
	}
	if now.After(e.expires) {
		delete(c.entries, key)
		return false, false
	}
	return e.live, true
}

func (c *liveCache) put(key string, live bool, expires time.Time) {
	c.entries[key] = liveCacheEntry{live: live, expires: expires}
}

// stripReadOnlyMountsForDevcontainer removes read-only volumeMounts from a
// devcontainer worker's containers[0], logging each one it drops.
//
// WHY: in devcontainer mode containers[0] becomes coder/envbuilder, which
// rebuilds "/" and temp-remounts every mount it finds. That fails on a
// read-only mount and crash-loops the Pod — #1187 took down every devcontainer
// repo exactly this way. #1187's fix stopped the dispatcher INJECTING read-only
// Secret mounts, but it does not cover mounts the shared job template declares
// on containers[0]: overlayDevcontainer rewrites image/command/env/
// securityContext and never touched volumeMounts, so those passed straight
// through (#1405).
//
// containers[0] ONLY. Init containers are not replaced by envbuilder and run
// with their own images, so their read-only mounts are fine — install-kubectl
// in particular MUST keep its read-only /toolchain mount, or kubectl delivery
// breaks for every devcontainer repo.
//
// Dropping a mount is correct rather than merely tolerable: a devcontainer repo
// declares its own environment, so anything the shared template mounts is not
// meant to reach it. The WARN names each dropped mount so a later "tool is
// mysteriously missing" is greppable rather than invisible.
func stripReadOnlyMountsForDevcontainer(ctx context.Context, c0 map[string]any, volumes []any, issue agent.Issue) {
	mounts, _ := c0["volumeMounts"].([]any)
	if len(mounts) == 0 {
		return
	}
	alwaysRO := alwaysReadOnlyVolumeNames(volumes)
	kept := make([]any, 0, len(mounts))
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		if mm == nil {
			kept = append(kept, m)
			continue
		}
		name, _ := mm["name"].(string)
		readOnly, _ := mm["readOnly"].(bool)
		// An ImageVolume is mounted read-only by the kubelet whatever the field
		// says, so trusting readOnly alone would let an ImageVolume added
		// without the flag re-open this exact bug.
		byVolumeType := alwaysRO[name]
		if !readOnly && !byVolumeType {
			kept = append(kept, m)
			continue
		}
		reason := "readOnly: true"
		if !readOnly {
			reason = "backed by a volume type the kubelet always mounts read-only (image/secret/configMap/projected/downwardAPI), regardless of the readOnly field"
		}
		mountPath, _ := mm["mountPath"].(string)
		slog.WarnContext(ctx,
			"dropping read-only volumeMount for a devcontainer worker: envbuilder temp-remounts \"/\" and fails on read-only mounts, so this is NOT delivered — the repo's devcontainer must provide it (issue #1405)",
			"component", "k8s", "issue", issue.Number, "issueURL", issue.URL,
			"mount", name, "mountPath", mountPath, "reason", reason)
	}
	if len(kept) == len(mounts) {
		return
	}
	c0["volumeMounts"] = kept
}

// alwaysReadOnlyVolumeSources are the volume types the kubelet mounts read-only
// no matter what volumeMount.readOnly says. A mount referencing one is therefore
// read-only even when the flag is absent, so the flag alone cannot be trusted.
//
// `secret` matters most: a read-only Secret volume is what crash-looped every
// devcontainer repo in #1187 in the first place, and such a mount declared in
// the job template without an explicit readOnly:true would otherwise sail
// straight through this filter.
var alwaysReadOnlyVolumeSources = []string{"image", "secret", "configMap", "projected", "downwardAPI"}

// alwaysReadOnlyVolumeNames returns the names of volumes whose type forces a
// read-only mount regardless of the volumeMount's own readOnly field.
func alwaysReadOnlyVolumeNames(volumes []any) map[string]bool {
	out := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		vm, _ := v.(map[string]any)
		if vm == nil {
			continue
		}
		name, _ := vm["name"].(string)
		if name == "" {
			continue
		}
		for _, src := range alwaysReadOnlyVolumeSources {
			if _, ok := vm[src]; ok {
				out[name] = true
				break
			}
		}
	}
	return out
}
