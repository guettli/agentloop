package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"github.com/guettli/agentloop/internal/devcontainersshd"
	"github.com/guettli/agentloop/internal/envbuilderrun"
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
// The prebuild Job runs envbuilder once, building and pushing the image
// (ENVBUILDER_PUSH_IMAGE) under `agentloop envbuilder-build`, which ends its
// log with the pushed image's digest. The daemon reads that digest from the
// log and records it in its own state file
// — the only record it trusts. The registry tag it also sets
// (prebuilt-<loop>-<key>) exists to keep a garbage collector off the image,
// which has no tag of its own (kaniko moves the repo's :latest with every
// push); the cache repo's push credential is in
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
	// buildContainer is the prebuild Pod's container; its log ends with the
	// pushed image.
	buildContainer = "build"
	// cachedImagePrefix starts the line naming the pushed image.
	cachedImagePrefix = envbuilderrun.ImagePrefix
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
	previous  map[string]string    // loop/base -> newest image of any week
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

// prebuildState is the state file: the images per loop/key, and per
// loop/base (key without the week) the newest one, which workers keep using
// while the next week's image is built.
type prebuildState struct {
	Images   map[string]string `json:"images"`
	Previous map[string]string `json:"previous,omitempty"`
	// Latest is per loop the image its workers last ran, which the loop's
	// IDE workspace template uses. Kept across restarts: otherwise every
	// daemon start puts the templates back on envbuilder until each loop's
	// next worker run.
	Latest map[string]string `json:"latest,omitempty"`
}

// NewPrebuilds returns a Prebuilds that keeps its images in statePath ("":
// memory only). A missing or unreadable file starts empty.
func NewPrebuilds(statePath string) *Prebuilds {
	p := &Prebuilds{
		statePath: statePath,
		ready:     map[string]string{},
		previous:  map[string]string{},
		verified:  map[string]time.Time{},
		latest:    map[string]string{},
		checked:   map[string]time.Time{},
		failedAt:  map[string]time.Time{},
		failures:  map[string]int{},
		now:       time.Now,
	}
	if statePath != "" {
		if data, err := os.ReadFile(statePath); err == nil {
			var state prebuildState
			if json.Unmarshal(data, &state) == nil {
				if state.Images != nil {
					p.ready = state.Images
				}
				if state.Previous != nil {
					p.previous = state.Previous
				}
				if state.Latest != nil {
					p.latest = state.Latest
				}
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
	data, err := json.MarshalIndent(prebuildState{Images: p.ready, Previous: p.previous, Latest: p.latest}, "", "  ")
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

// prebuildBase is the week-independent part of the loop's image key: the
// content key and every dispatcher setting that changes what envbuilder
// produces (including the template's own ENVBUILDER_* and KANIKO_* env).
func (d *JobDispatcher) prebuildBase(contentKey string) string {
	parts := []string{contentKey, d.envbuilderImage(), d.EnvbuilderCacheRepo, d.WorkerImage, "sshd " + devcontainersshd.Version()}
	parts = append(parts, templateBuildEnv(d.Template)...)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:20]
}

// prebuildKey is the full key of the loop's devcontainer image: the base and
// the ISO week of now, so base images and features are refreshed weekly.
func (d *JobDispatcher) prebuildKey(contentKey string, now time.Time) string {
	year, week := now.UTC().ISOWeek()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\nweek %d-%02d", d.prebuildBase(contentKey), year, week)))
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

// resolve returns the prebuilt image of ref, starting or collecting the
// prebuild Job on the way. While the current key has no image, it returns the
// newest image of the same base (last week's), or "".
func (p *Prebuilds) resolve(ctx context.Context, d *JobDispatcher, ref agent.DevcontainerRef) (string, error) {
	now := p.now()
	key := d.prebuildKey(ref.Key, now)
	id := d.LoopName + "/" + key
	baseID := d.LoopName + "/" + d.prebuildBase(ref.Key)
	repo := d.EnvbuilderCacheRepo
	if repo == "" {
		// The daemon refuses --devcontainer-prebuild without a cache repo;
		// this only guards other callers. There is no repo to tag images in.
		return "", errors.New("prebuilt devcontainer images need EnvbuilderCacheRepo (--envbuilder-cache-repo)")
	}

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
			p.setLatest(ctx, d.LoopName, image)
			p.mu.Unlock()
			return image, nil
		}
	}

	p.mu.Lock()
	fallback := p.previous[baseID]
	if fallback != "" {
		p.setLatest(ctx, d.LoopName, fallback)
	}
	if last, ok := p.checked[id]; ok && now.Sub(last) < prebuildRecheck {
		p.mu.Unlock()
		return fallback, nil
	}
	p.checked[id] = now
	p.mu.Unlock()

	name := PrebuildJobName(d.LoopName, key)
	job, err := d.Client.GetJob(ctx, d.Namespace, name)
	if IsNotFound(err) {
		if busy, err := d.otherPrebuildRunning(ctx, key); err != nil || busy {
			// One prebuild per loop at a time: an older key's build finishes
			// (or is cleared) first, so a burst of commits does not start a
			// burst of builds.
			return fallback, err
		}
		p.startPrebuild(ctx, d, id, name, key, ref)
		return fallback, nil
	}
	if err != nil {
		return fallback, fmt.Errorf("get prebuild Job %s: %w", name, err)
	}
	if job.Metadata.Labels[prebuildKeyLabel] != key || job.Metadata.Labels[prebuildLoopLabel] != labelSafe(d.LoopName) {
		// Not ours (a name clash): leave it alone, build with envbuilder.
		return fallback, fmt.Errorf("Job %s exists but belongs to another loop or key", name)
	}
	switch prebuildOutcome(job.Status) {
	case "Complete":
		image, permanent, err := p.collect(ctx, d, name, repo, prebuildTag(d.LoopName, key))
		if err != nil && !permanent {
			// The build is done; a transient error reading or tagging it is
			// retried next lookup, the Job kept.
			return fallback, err
		}
		d.deletePrebuildJob(ctx, name)
		if err != nil {
			p.noteFailure(ctx, d, id, name, err)
			return fallback, nil
		}
		slog.InfoContext(ctx, "prebuilt devcontainer image ready",
			"component", "k8s", "loop", d.LoopName, "job", name, "image", image)
		return p.markReady(d.LoopName, id, baseID, image), nil
	case "Failed":
		p.noteFailure(ctx, d, id, name, nil)
		if p.retryDue(id) {
			d.deletePrebuildJob(ctx, name)
		}
		return fallback, nil
	default:
		return fallback, nil // still building
	}
}

// otherPrebuildRunning reports whether a prebuild Job of this loop for
// another key is still running. Finished ones for other keys are deleted:
// nothing collects them, their key is no longer current.
func (d *JobDispatcher) otherPrebuildRunning(ctx context.Context, key string) (bool, error) {
	jobs, err := d.Client.ListJobs(ctx, d.Namespace, prebuildLoopLabel+"="+labelSafe(d.LoopName))
	if err != nil {
		return false, fmt.Errorf("list prebuild Jobs: %w", err)
	}
	busy := false
	for _, j := range jobs {
		if j.Metadata.Labels[prebuildKeyLabel] == key {
			continue
		}
		if prebuildOutcome(j.Status) == "" {
			busy = true
			continue
		}
		d.deletePrebuildJob(ctx, j.Metadata.Name)
	}
	return busy, nil
}

// collect reads and tags a finished prebuild. permanent marks an error that
// another try would not fix (the log names no image).
func (p *Prebuilds) collect(ctx context.Context, d *JobDispatcher, name, repo, tag string) (string, bool, error) {
	reg, err := p.registryFor(ctx, d)
	if err != nil {
		return "", false, err
	}
	return d.collectPrebuild(ctx, reg, name, repo, tag)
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
	for k, v := range p.previous {
		if v == image {
			delete(p.previous, k)
		}
	}
	if p.latest[d.LoopName] == image {
		delete(p.latest, d.LoopName)
	}
	if err := p.save(); err != nil {
		slog.WarnContext(ctx, "could not save prebuilt image state", "component", "k8s", "err", err)
	}
	return false
}

// setLatest records image as loop's latest, saving the state when it changed.
// Called with p.mu held.
func (p *Prebuilds) setLatest(ctx context.Context, loop, image string) {
	if p.latest[loop] == image {
		return
	}
	p.latest[loop] = image
	if err := p.save(); err != nil {
		slog.WarnContext(ctx, "could not save prebuilt image state", "component", "k8s", "err", err)
	}
}

func (p *Prebuilds) markReady(loop, id, baseID, image string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ready[id] = image
	p.previous[baseID] = image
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
// running. A Job that cannot be created (quota, admission) is a failure of
// its own, with the same backoff.
func (p *Prebuilds) startPrebuild(ctx context.Context, d *JobDispatcher, id, name, key string, ref agent.DevcontainerRef) {
	if !p.retryDue(id) {
		return
	}
	job, err := d.buildPrebuildJob(ctx, name, key, ref)
	if err == nil {
		if err = d.Client.CreateJob(ctx, d.Namespace, job); IsConflict(err) {
			err = nil
		}
	}
	if err != nil {
		p.mu.Lock()
		delete(p.failedAt, id) // a new failure, counted and logged afresh
		p.mu.Unlock()
		p.noteFailure(ctx, d, id, name, fmt.Errorf("create prebuild Job: %w", err))
		return
	}
	p.mu.Lock()
	delete(p.failedAt, id)
	p.mu.Unlock()
	slog.InfoContext(ctx, "started devcontainer prebuild",
		"component", "k8s", "loop", d.LoopName, "job", name, "commit", ref.Commit)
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

// collectPrebuild reads the digest from the finished Job's build log and tags
// it (for garbage-collection protection only). permanent is true when the
// logs were read (or are gone) and name no image.
func (d *JobDispatcher) collectPrebuild(ctx context.Context, reg *registryClient, name, repo, tag string) (image string, permanent bool, err error) {
	pods, err := d.Client.ListPodsForJob(ctx, d.Namespace, name)
	if err != nil {
		return "", false, fmt.Errorf("list Pods of prebuild Job %s: %w", name, err)
	}
	var digest string
	var logErr error
	for _, pod := range pods {
		log, err := d.Client.GetPodLog(ctx, d.Namespace, pod.Metadata.Name, buildContainer, 50, 64<<10)
		if err != nil {
			if !IsNotFound(err) {
				logErr = err
			}
			continue
		}
		if digest, err = parseCachedImage(log, repo); err == nil {
			break
		}
	}
	if digest == "" {
		if logErr != nil {
			return "", false, fmt.Errorf("read build log of prebuild Job %s: %w", name, logErr)
		}
		return "", true, fmt.Errorf("prebuild Job %s succeeded but no Pod log names an image in %s", name, repo)
	}
	if err := reg.Tag(ctx, repo, digest, tag); err != nil {
		return "", false, fmt.Errorf("tag prebuilt image: %w", err)
	}
	return repo + "@" + digest, false, nil
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// parseCachedImage finds the last "ENVBUILDER_CACHED_IMAGE=<repo>@<digest>"
// line in the build log and returns the digest. The supervisor writes it after
// envbuilder's output; a line repo code printed could at most name another
// image in the cache repo, which the cache push credential in the same Pod
// lets it overwrite anyway. An image in any other repo is refused: the daemon
// runs only what was pushed to its cache repo.
func parseCachedImage(log []byte, repo string) (string, error) {
	var ref string
	for _, line := range strings.Split(string(log), "\n") {
		if r, ok := strings.CutPrefix(strings.TrimSpace(line), cachedImagePrefix); ok {
			ref = r
		}
	}
	if ref == "" {
		return "", fmt.Errorf("no %s line", cachedImagePrefix)
	}
	got, digest, ok := strings.Cut(ref, "@")
	if !ok || normalizeRepo(got) != normalizeRepo(repo) || !digestRE.MatchString(digest) {
		return "", fmt.Errorf("unexpected cached image %q (want %s@sha256:…)", ref, repo)
	}
	return digest, nil
}

// normalizeRepo spells a repository the way kaniko reports a push
// (go-containerregistry's name.Repository.Name): Docker Hub as
// index.docker.io, with library/ for an official image.
func normalizeRepo(repo string) string {
	host, path, ok := strings.Cut(repo, "/")
	if !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		host, path = "index.docker.io", repo
	}
	if host == "docker.io" {
		host = "index.docker.io"
	}
	if host == "index.docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	return host + "/" + path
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
// keeps the layer cache, since pushing is its purpose. Its clone init container
// gets no forge token either (shareCloneCredentials finds none on the
// credential-free build container), so a private repo's prebuild cannot clone
// and fails; workers then keep building with envbuilder.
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
	env.EnvbuilderCacheRepo = d.EnvbuilderCacheRepo
	env.PrebuiltImage = ""
	run := podRun{
		Argv:        []string{"true"},
		Spec:        agent.StartSpec{CloneDir: workspaceCloneDir},
		Clone:       env.GRPC,
		CloneCommit: ref.Commit,
		Secrets:     noConventionSecrets,
	}
	spec, err := buildPodSpec(ctx, env, run)
	if err != nil {
		return nil, err
	}
	if err := prepareBuildContainer(spec, env.AgentloopBinary); err != nil {
		return nil, err
	}
	if err := addSSHDInit(spec, env.AgentloopBinary); err != nil {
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

// prepareBuildContainer turns the devcontainer Pod's envbuilder container
// into the prebuild's one container, "build": envbuilder builds and pushes the
// image (ENVBUILDER_PUSH_IMAGE) under `agentloop envbuilder-build` (from
// binary, the injected agentloop). That supervisor ends the step successfully
// once envbuilder reported the push, even when envbuilder then hangs, and
// prints the pushed image as the log's last line
// (ENVBUILDER_CACHED_IMAGE=<repo>@<digest>); see package envbuilderrun.
// Template sidecars are dropped; they would keep the Job running.
//
// The pushed digest is the one to record: envbuilder's own cache probe
// (ENVBUILDER_GET_CACHED_IMAGE) reassembles the image from the cached layers
// and can name a digest that was never pushed (seen in prod, 2026-11-16).
func prepareBuildContainer(spec PodSpec, binary string) error {
	if binary == "" {
		return fmt.Errorf("k8s: prebuild needs the agentloop binary in the Pod")
	}
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return fmt.Errorf("k8s: prebuild Pod has no container")
	}
	build, _ := containers[0].(map[string]any)
	if build == nil {
		return fmt.Errorf("k8s: prebuild Pod container is not an object")
	}
	build["name"] = buildContainer
	argv := stringSlice(build["command"])
	if len(argv) == 0 {
		argv = []string{prebuiltEnvbuilderBinary}
	}
	argv = append(argv, stringSlice(build["args"])...)
	build["command"] = append([]string{binary, envbuilderrun.Command, "--"}, argv...)
	delete(build, "args")
	spec["containers"] = []any{build}
	return nil
}

// sshdInitContainer is the prebuild's init container that adds the
// agentloop-sshd feature to the clone (#1516 A4).
const sshdInitContainer = "devcontainer-sshd"

// addSSHDInit appends, after clone-repo, the init container that adds the
// agentloop-sshd feature to the cloned devcontainer, so the prebuilt image
// carries sshd for IDE workspaces (package devcontainersshd). It runs binary
// (the injected agentloop) in clone-repo's image with clone-repo's mounts, so
// it may write the checkout, and gets the build container's
// ENVBUILDER_DEVCONTAINER_DIR / _JSON_PATH / ENVBUILDER_DOCKERFILE_PATH (and
// envFrom) to find the same devcontainer.json envbuilder builds, or to see that
// it builds none. Without clone-repo (no RunStore clone: envbuilder clones
// by itself) there is no checkout to add it to; the image is built without
// sshd, and workspaces on it run without one.
func addSSHDInit(spec PodSpec, binary string) error {
	inits, _ := spec["initContainers"].([]any)
	var clone map[string]any
	for _, raw := range inits {
		if c, _ := raw.(map[string]any); c != nil && c["name"] == "clone-repo" {
			clone = c
		}
	}
	if clone == nil {
		return nil
	}
	init := map[string]any{
		"name":                     sshdInitContainer,
		"image":                    clone["image"],
		"command":                  []string{binary, devcontainersshd.Command, workspaceCloneDir},
		"volumeMounts":             clone["volumeMounts"],
		"terminationMessagePolicy": "FallbackToLogsOnError",
	}
	if sc, ok := clone["securityContext"]; ok {
		init["securityContext"] = sc
	}
	containers, _ := spec["containers"].([]any)
	build, _ := containers[0].(map[string]any)
	envs, _ := build["env"].([]any)
	var pass []any
	for _, raw := range envs {
		e, _ := raw.(map[string]any)
		switch e["name"] {
		case "ENVBUILDER_DEVCONTAINER_DIR", "ENVBUILDER_DEVCONTAINER_JSON_PATH", "ENVBUILDER_DOCKERFILE_PATH":
			pass = append(pass, e)
		}
	}
	if len(pass) > 0 {
		init["env"] = pass
	}
	// The same settings may come from the build container's envFrom (the
	// workspace environment keeps only ConfigMaps there).
	if envFrom, ok := build["envFrom"]; ok {
		init["envFrom"] = envFrom
	}
	spec["initContainers"] = append(inits, init)
	return nil
}

// stringSlice reads a container's command or args, which is []string when
// built in Go and []any when decoded from a template.
func stringSlice(v any) []string {
	switch v := v.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
