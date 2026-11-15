package k8s

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// Prebuilt devcontainer images (saas plan #1516, step A3).
//
// A devcontainer worker normally runs coder/envbuilder, which builds the repo's
// .devcontainer into the container's root filesystem before the agent starts —
// minutes on every run, even with the layer cache. Instead the daemon builds
// each devcontainer once, in a prebuild Job, and workers (and the loop's IDE
// workspace template) run the result directly.
//
// The image is identified by a key: the loop's devcontainer content key (git
// tree of .devcontainer/ on the base branch, see agent.DevcontainerRef), plus
// everything else that shapes envbuilder's output, plus the ISO week — so base
// images and devcontainer features are picked up again weekly, as the old
// 7-day layer-cache expiry did. Until an image for the current key exists,
// workers keep building with envbuilder as before; nothing waits on a
// prebuild.
//
// The prebuild Job is envbuilder twice: an init container builds and pushes
// the image (ENVBUILDER_PUSH_IMAGE), then the main container asks envbuilder
// for the pushed image's digest (ENVBUILDER_GET_CACHED_IMAGE). The daemon
// reads that digest from the probe's log and records it in its own state file
// — the only record it trusts. The registry tag it also sets
// (prebuilt-<loop>-<key>) exists to keep a garbage collector off the image,
// which envbuilder pushes untagged; the cache repo's push credential is in
// every devcontainer worker, so a tag could be moved by any of them and is
// never read back.

const (
	// prebuildRetry is how long a failed prebuild Job is kept (for an operator
	// to read) before it is deleted and tried again. It doubles with each
	// further failure of the same key, up to prebuildRetryMax.
	prebuildRetry    = time.Hour
	prebuildRetryMax = 24 * time.Hour
	// prebuildRecheck throttles the Job lookups of a key whose image is not
	// there yet: one round per minute is plenty for a build that takes
	// minutes.
	prebuildRecheck = time.Minute
	// prebuildReverify is how often a recorded image is checked to still be
	// in the registry, so a deleted or garbage-collected image falls back to
	// envbuilder instead of failing every run with ImagePullBackOff.
	prebuildReverify = 10 * time.Minute
	// prebuildLookupTimeout bounds one tick's prebuild work for one loop.
	prebuildLookupTimeout = 30 * time.Second
	// prebuildDeadline bounds one prebuild Job.
	prebuildDeadline = int64(3600)
	// prebuildTTL is how long Kubernetes keeps a finished prebuild Job.
	prebuildTTL = int32(24 * 3600)
	// probeContainer is the prebuild Pod's container that prints the digest.
	probeContainer = "probe"
	// cachedImagePrefix starts envbuilder's probe output line.
	cachedImagePrefix = "ENVBUILDER_CACHED_IMAGE="
	// Labels of a prebuild Job. Deliberately not agentloop.io/loop, which
	// selects the loop's worker Jobs (Adopt).
	prebuildLoopLabel = "agentloop.io/prebuild-loop"
	prebuildKeyLabel  = "agentloop.io/prebuild-key"
)

// Prebuilds remembers which prebuilt image belongs to which devcontainer key.
// Dispatchers are rebuilt every tick and share one Prebuilds. Images are
// persisted in a JSON file (statePath), so a daemon restart does not rebuild.
type Prebuilds struct {
	mu        sync.Mutex
	statePath string
	ready     map[string]string    // loop/key -> image (repo@digest)
	verified  map[string]time.Time // loop/key -> last registry check of the image
	latest    map[string]string    // loop -> image last handed to a worker
	checked   map[string]time.Time // loop/key -> last Job lookup
	failedAt  map[string]time.Time // loop/key -> current failure first seen
	failures  map[string]int       // loop/key -> consecutive failed prebuilds
	now       func() time.Time
	// registry, when set, replaces the client built from the cache Secret
	// (tests).
	registry *registryClient
}

// NewPrebuilds returns a Prebuilds that keeps its images in statePath ("":
// memory only). A missing or unreadable file starts empty.
func NewPrebuilds(statePath string) *Prebuilds {
	p := &Prebuilds{
		statePath: statePath,
		ready:     map[string]string{},
		verified:  map[string]time.Time{},
		latest:    map[string]string{},
		checked:   map[string]time.Time{},
		failedAt:  map[string]time.Time{},
		failures:  map[string]int{},
		now:       time.Now,
	}
	if statePath != "" {
		if data, err := os.ReadFile(statePath); err == nil {
			var state struct {
				Images map[string]string `json:"images"`
			}
			if json.Unmarshal(data, &state) == nil && state.Images != nil {
				p.ready = state.Images
			}
		}
	}
	return p
}

// save writes the images to statePath. Called with p.mu held.
func (p *Prebuilds) save() error {
	if p.statePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(struct {
		Images map[string]string `json:"images"`
	}{p.ready}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.statePath), 0o755); err != nil {
		return err
	}
	tmp := p.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.statePath)
}

// Latest returns the prebuilt image a worker of loop last ran, or "". The IDE
// workspace template uses it; it may lag a .devcontainer change by one tick.
func (p *Prebuilds) Latest(loop string) string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latest[loop]
}

// WantsDevcontainerRef implements agent.DevcontainerPreparer.
func (d *JobDispatcher) WantsDevcontainerRef() bool {
	return d.Prebuilds != nil && d.Devcontainer
}

// UseDevcontainer implements agent.DevcontainerPreparer: it makes this
// dispatcher's devcontainer Pods run the prebuilt image of ref when there is
// one, and starts its prebuild when there is not. Without Prebuilds, outside
// devcontainer mode, or for the zero ref (unknown), Pods build with
// envbuilder. A lookup failure is logged and also means envbuilder.
func (d *JobDispatcher) UseDevcontainer(ctx context.Context, ref agent.DevcontainerRef) {
	d.prebuiltImage = ""
	if !d.WantsDevcontainerRef() || ref.Key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, prebuildLookupTimeout)
	defer cancel()
	image, err := d.Prebuilds.resolve(ctx, d, ref)
	if err != nil {
		slog.WarnContext(ctx, "prebuilt devcontainer image lookup failed; building with envbuilder",
			"component", "k8s", "loop", d.LoopName, "err", err)
		return
	}
	d.prebuiltImage = image
}

var _ agent.DevcontainerPreparer = (*JobDispatcher)(nil)

// prebuildKey is the full key of the loop's devcontainer image: the content
// key, every dispatcher setting that changes what envbuilder produces
// (including the template's own ENVBUILDER_* and KANIKO_* env), and the ISO
// week of now.
func (d *JobDispatcher) prebuildKey(contentKey string, now time.Time) string {
	year, week := now.UTC().ISOWeek()
	parts := []string{
		contentKey, d.envbuilderImage(), d.envbuilderCacheRepo(), d.WorkerImage,
		fmt.Sprintf("week %d-%02d", year, week),
	}
	parts = append(parts, templateBuildEnv(d.Template)...)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:20]
}

// templateBuildEnv is container[0]'s ENVBUILDER_* and KANIKO_* env of the
// template, sorted, as "NAME=value" (valueFrom refs as their JSON).
func templateBuildEnv(template PodSpec) []string {
	containers, _ := template["containers"].([]any)
	if len(containers) == 0 {
		return nil
	}
	c0, _ := containers[0].(map[string]any)
	envs, _ := c0["env"].([]any)
	var out []string
	for _, raw := range envs {
		e, _ := raw.(map[string]any)
		name, _ := e["name"].(string)
		if !strings.HasPrefix(name, "ENVBUILDER_") && !strings.HasPrefix(name, "KANIKO_") {
			continue
		}
		value, _ := json.Marshal([]any{e["value"], e["valueFrom"]})
		out = append(out, name+"="+string(value))
	}
	sort.Strings(out)
	return out
}

// prebuildTag is the registry tag of a prebuilt image.
func prebuildTag(loop, key string) string {
	return "prebuilt-" + tagSafe(loop) + "-" + key
}

var tagUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

func tagSafe(s string) string {
	s = tagUnsafe.ReplaceAllString(s, "-")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// labelSafe makes s a valid label value (DNS-1123, at most 63 bytes).
func labelSafe(s string) string {
	s = dns1123(s)
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}

// PrebuildJobName is the Job that builds a loop's devcontainer image for key.
// The key comes first: SafeJobName truncates from the end, and two keys must
// never share a name. A truncated loop name only costs readability; the Job
// is also labelled with both.
func PrebuildJobName(loop, key string) string {
	return SafeJobName("agentloop-prebuild", key[:12], loop)
}

func prebuildLabels(loop, key string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "agentloop-prebuild",
		"app.kubernetes.io/managed-by": "agentloop",
		prebuildLoopLabel:              labelSafe(loop),
		prebuildKeyLabel:               key,
	}
}

// resolve returns the prebuilt image of ref, or "" while there is none,
// starting or collecting the prebuild Job on the way.
func (p *Prebuilds) resolve(ctx context.Context, d *JobDispatcher, ref agent.DevcontainerRef) (string, error) {
	now := p.now()
	key := d.prebuildKey(ref.Key, now)
	id := d.LoopName + "/" + key
	repo := d.envbuilderCacheRepo()

	p.mu.Lock()
	image, ready := p.ready[id]
	stale := now.Sub(p.verified[id]) >= prebuildReverify
	p.mu.Unlock()
	if ready {
		if stale && !p.stillThere(ctx, d, id, repo, image) {
			slog.WarnContext(ctx, "prebuilt devcontainer image is gone from the registry; rebuilding",
				"component", "k8s", "loop", d.LoopName, "image", image)
		} else {
			p.mu.Lock()
			p.latest[d.LoopName] = image
			p.mu.Unlock()
			return image, nil
		}
	}

	p.mu.Lock()
	if last, ok := p.checked[id]; ok && now.Sub(last) < prebuildRecheck {
		p.mu.Unlock()
		return "", nil
	}
	p.checked[id] = now
	p.mu.Unlock()

	name := PrebuildJobName(d.LoopName, key)
	job, err := d.Client.GetJob(ctx, d.Namespace, name)
	if IsNotFound(err) {
		return "", p.startPrebuild(ctx, d, id, name, key, ref)
	}
	if err != nil {
		return "", fmt.Errorf("get prebuild Job %s: %w", name, err)
	}
	if job.Metadata.Labels[prebuildKeyLabel] != key {
		// Not ours (a name clash): leave it alone, build with envbuilder.
		return "", fmt.Errorf("Job %s exists but is labelled for key %q, not %q", name, job.Metadata.Labels[prebuildKeyLabel], key)
	}
	switch prebuildOutcome(job.Status) {
	case "Complete":
		reg, err := p.registryFor(ctx, d)
		if err == nil {
			image, err = d.collectPrebuild(ctx, reg, name, repo, prebuildTag(d.LoopName, key))
		}
		d.deletePrebuildJob(ctx, name)
		if err != nil {
			p.noteFailure(ctx, d, id, name, err)
			return "", nil
		}
		slog.InfoContext(ctx, "prebuilt devcontainer image ready",
			"component", "k8s", "loop", d.LoopName, "job", name, "image", image)
		return p.markReady(d.LoopName, id, image), nil
	case "Failed":
		p.noteFailure(ctx, d, id, name, nil)
		if p.retryDue(id) {
			d.deletePrebuildJob(ctx, name)
		}
		return "", nil
	default:
		return "", nil // still building
	}
}

// stillThere reports whether image is still in the registry, recording the
// check. Only a definite "not found" drops the image; a registry error keeps
// it (a flaky registry must not switch every worker back to envbuilder).
func (p *Prebuilds) stillThere(ctx context.Context, d *JobDispatcher, id, repo, image string) bool {
	_, digest, _ := strings.Cut(image, "@")
	reg, err := p.registryFor(ctx, d)
	found := true
	if err == nil {
		var lookupErr error
		_, found, lookupErr = reg.Digest(ctx, repo, digest)
		if lookupErr != nil {
			found = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if found {
		p.verified[id] = p.now()
		return true
	}
	delete(p.ready, id)
	delete(p.verified, id)
	if p.latest[d.LoopName] == image {
		delete(p.latest, d.LoopName)
	}
	if err := p.save(); err != nil {
		slog.WarnContext(ctx, "could not save prebuilt image state", "component", "k8s", "err", err)
	}
	return false
}

func (p *Prebuilds) markReady(loop, id, image string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ready[id] = image
	p.verified[id] = p.now()
	p.latest[loop] = image
	delete(p.failedAt, id)
	delete(p.failures, id)
	if err := p.save(); err != nil {
		slog.Warn("could not save prebuilt image state; the next daemon start rebuilds", "component", "k8s", "err", err)
	}
	return image
}

// retryDue reports whether the current failure of id is older than its
// backoff: prebuildRetry, doubled per earlier consecutive failure, capped.
func (p *Prebuilds) retryDue(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	failedAt, failed := p.failedAt[id]
	if !failed {
		return true
	}
	wait := prebuildRetry
	for i := 1; i < p.failures[id] && wait < prebuildRetryMax; i++ {
		wait *= 2
	}
	if wait > prebuildRetryMax {
		wait = prebuildRetryMax
	}
	return p.now().Sub(failedAt) >= wait
}

// startPrebuild creates the prebuild Job unless a failure's backoff is still
// running.
func (p *Prebuilds) startPrebuild(ctx context.Context, d *JobDispatcher, id, name, key string, ref agent.DevcontainerRef) error {
	if !p.retryDue(id) {
		return nil
	}
	job, err := d.buildPrebuildJob(ctx, name, key, ref)
	if err != nil {
		return err
	}
	if err := d.Client.CreateJob(ctx, d.Namespace, job); err != nil && !IsConflict(err) {
		return fmt.Errorf("create prebuild Job %s: %w", name, err)
	}
	p.mu.Lock()
	delete(p.failedAt, id)
	p.mu.Unlock()
	slog.InfoContext(ctx, "started devcontainer prebuild",
		"component", "k8s", "loop", d.LoopName, "job", name, "commit", ref.Commit)
	return nil
}

// noteFailure records a failed prebuild of id, logging it once per failure.
func (p *Prebuilds) noteFailure(ctx context.Context, d *JobDispatcher, id, name string, cause error) {
	p.mu.Lock()
	_, seen := p.failedAt[id]
	if !seen {
		p.failedAt[id] = p.now()
		p.failures[id]++
	}
	n := p.failures[id]
	p.mu.Unlock()
	if seen {
		return
	}
	attrs := []any{"component", "k8s", "loop", d.LoopName, "job", name, "consecutive_failures", n}
	if cause != nil {
		attrs = append(attrs, "err", cause)
	}
	slog.ErrorContext(ctx, "devcontainer prebuild failed; workers keep building with envbuilder until a retry succeeds", attrs...)
}

func (d *JobDispatcher) deletePrebuildJob(ctx context.Context, name string) {
	if err := d.Client.DeleteJob(ctx, d.Namespace, name); err != nil && !IsNotFound(err) {
		slog.WarnContext(ctx, "could not delete prebuild Job",
			"component", "k8s", "loop", d.LoopName, "job", name, "err", err)
	}
}

// prebuildOutcome is "Complete", "Failed" or "" (running) for a Job status.
func prebuildOutcome(s JobStatus) string {
	for _, c := range s.Conditions {
		if c.Status == "True" && (c.Type == "Complete" || c.Type == "Failed") {
			return c.Type
		}
	}
	return ""
}

// collectPrebuild reads the digest from the finished Job's probe log and tags
// it (for garbage-collection protection only).
func (d *JobDispatcher) collectPrebuild(ctx context.Context, reg *registryClient, name, repo, tag string) (string, error) {
	pods, err := d.Client.ListPodsForJob(ctx, d.Namespace, name)
	if err != nil {
		return "", fmt.Errorf("list Pods of prebuild Job %s: %w", name, err)
	}
	var digest string
	for _, pod := range pods {
		log, err := d.Client.GetPodLog(ctx, d.Namespace, pod.Metadata.Name, probeContainer, 50, 64<<10)
		if err != nil {
			continue
		}
		if digest, err = parseCachedImage(log, repo); err == nil {
			break
		}
	}
	if digest == "" {
		return "", fmt.Errorf("prebuild Job %s succeeded but no Pod log names an image in %s", name, repo)
	}
	if err := reg.Tag(ctx, repo, digest, tag); err != nil {
		return "", fmt.Errorf("tag prebuilt image: %w", err)
	}
	return repo + "@" + digest, nil
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// parseCachedImage finds envbuilder's "ENVBUILDER_CACHED_IMAGE=<repo>@<digest>"
// line and returns the digest. An image in any other repo is refused: the
// daemon runs only what was pushed to its cache repo.
func parseCachedImage(log []byte, repo string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(log))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		ref, ok := strings.CutPrefix(line, cachedImagePrefix)
		if !ok {
			continue
		}
		got, digest, ok := strings.Cut(ref, "@")
		if !ok || got != repo || !digestRE.MatchString(digest) {
			return "", fmt.Errorf("unexpected cached image %q (want %s@sha256:…)", ref, repo)
		}
		return digest, nil
	}
	return "", fmt.Errorf("no %s line", cachedImagePrefix)
}

// registryFor returns a client with the cache Secret's credentials.
func (p *Prebuilds) registryFor(ctx context.Context, d *JobDispatcher) (*registryClient, error) {
	if p.registry != nil {
		return p.registry, nil
	}
	secret := devcontainerImages{CacheSecret: d.EnvbuilderCacheSecret}.cacheSecret()
	var s struct {
		Data map[string][]byte `json:"data"`
	}
	if err := d.Client.Get(ctx, fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", d.Namespace, secret), &s); err != nil {
		return nil, fmt.Errorf("read registry Secret %s: %w", secret, err)
	}
	return newRegistryClient(s.Data[".dockerconfigjson"])
}

// buildPrebuildJob is the Job that builds and pushes the loop's devcontainer
// image at ref.Commit. Its Pod is the loop's devcontainer worker Pod with the
// agent's credentials taken out, as for an IDE workspace: no template
// Secrets, no host access, no convention Secrets, no ServiceAccount token. It
// keeps the layer cache, since pushing is its purpose, and only its clone init
// container gets the RunStore token, to clone a private repo.
//
// Repo code runs in it (Dockerfile RUN steps, lifecycle scripts), as in every
// devcontainer worker, with the cache credential on /data. A lifecycle script
// that needs a Secret therefore fails the prebuild; workers then keep building
// with envbuilder.
func (d *JobDispatcher) buildPrebuildJob(ctx context.Context, name, key string, ref agent.DevcontainerRef) (*Job, error) {
	env, err := workspaceEnv(d.podEnv())
	if err != nil {
		return nil, err
	}
	env.EnvbuilderCacheRepo = d.envbuilderCacheRepo()
	env.PrebuiltImage = ""
	run := podRun{
		Argv:        []string{"true"},
		Spec:        agent.StartSpec{CloneDir: workspaceCloneDir},
		Clone:       env.GRPC,
		CloneCommit: ref.Commit,
		Secrets:     noConventionSecrets,
	}
	if env.GRPC != nil {
		run.CloneEnv = runstoreEnv(env.GRPC)
	}
	spec, err := buildPodSpec(ctx, env, run)
	if err != nil {
		return nil, err
	}
	if err := splitBuildAndProbe(spec); err != nil {
		return nil, err
	}
	spec["restartPolicy"] = "Never"
	spec["automountServiceAccountToken"] = false
	backoff := int32(0)
	deadline := prebuildDeadline
	ttl := prebuildTTL
	labels := prebuildLabels(d.LoopName, key)
	return &Job{
		Metadata: ObjectMeta{Name: name, Namespace: d.Namespace, Labels: labels},
		Spec: JobSpec{
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template:                PodTemplateSpec{Metadata: ObjectMeta{Name: name, Labels: labels}, Spec: spec},
		},
	}, nil
}

// splitBuildAndProbe turns the devcontainer Pod's envbuilder container into
// the last init container ("build": build, push, run `true`) and replaces the
// containers with one "probe": the same envbuilder with the same options plus
// ENVBUILDER_GET_CACHED_IMAGE, which prints the pushed image instead of
// building. Template sidecars are dropped; they would keep the Job running.
func splitBuildAndProbe(spec PodSpec) error {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return fmt.Errorf("k8s: prebuild Pod has no container")
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return fmt.Errorf("k8s: prebuild Pod container is not an object")
	}
	build, err := deepCopyPodSpec(c0)
	if err != nil {
		return err
	}
	build["name"] = "build"
	probe, err := deepCopyPodSpec(c0)
	if err != nil {
		return err
	}
	probe["name"] = probeContainer
	envs, _ := probe["env"].([]any)
	var kept []any
	for _, raw := range envs {
		e, _ := raw.(map[string]any)
		switch e["name"] {
		case "ENVBUILDER_PUSH_IMAGE", "ENVBUILDER_EXIT_ON_PUSH_FAILURE", "ENVBUILDER_INIT_SCRIPT", "ENVBUILDER_INIT_COMMAND":
			continue
		}
		kept = append(kept, raw)
	}
	probe["env"] = append(kept, envVar("ENVBUILDER_GET_CACHED_IMAGE", "true"))
	initContainers, _ := spec["initContainers"].([]any)
	spec["initContainers"] = append(initContainers, build)
	spec["containers"] = []any{probe}
	return nil
}
