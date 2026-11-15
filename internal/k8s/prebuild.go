package k8s

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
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
// The image is identified by a key: the git tree of .devcontainer/ on the
// loop's base branch (the loop computes that, see agent.DevcontainerPreparer),
// plus everything else that shapes envbuilder's output. Its registry tag is
// derived from the key, so a daemon restart finds an existing prebuild with
// one HEAD request. Until an image for the current key exists, workers keep
// building with envbuilder as before; nothing waits on a prebuild.
//
// The prebuild Job is envbuilder twice: an init container builds and pushes
// the image (ENVBUILDER_PUSH_IMAGE), then the main container asks envbuilder
// for the pushed image's digest (ENVBUILDER_GET_CACHED_IMAGE). envbuilder
// pushes untagged — as the repo's :latest, shared by every loop — so the
// daemon reads the digest from the probe's log and puts the key's tag on it,
// which also keeps a registry's garbage collector off the image.

const (
	// prebuildRetry is how long a failed prebuild Job is kept (for an operator
	// to read) before it is deleted and the next tick tries again.
	prebuildRetry = time.Hour
	// prebuildRecheck throttles the registry and Job lookups of a key whose
	// image is not there yet: one round per minute is plenty for a build that
	// takes minutes.
	prebuildRecheck = time.Minute
	// prebuildDeadline bounds one prebuild Job.
	prebuildDeadline = int64(3600)
	// prebuildTTL is how long Kubernetes keeps a finished prebuild Job.
	prebuildTTL = int32(24 * 3600)
	// probeContainer is the prebuild Pod's container that prints the digest.
	probeContainer = "probe"
	// cachedImagePrefix starts envbuilder's probe output line.
	cachedImagePrefix = "ENVBUILDER_CACHED_IMAGE="
)

// Prebuilds remembers, for the daemon's lifetime, which prebuilt image belongs
// to which devcontainer key. Dispatchers are rebuilt every tick and share one
// Prebuilds; the registry tags are the durable record, this is only a cache.
type Prebuilds struct {
	mu      sync.Mutex
	ready   map[string]string    // loop/key -> image (repo@digest)
	latest  map[string]string    // loop -> image last handed to a worker
	checked map[string]time.Time // loop/key -> last lookup
	failed  map[string]time.Time // loop/key -> first seen failed
	logged  map[string]bool      // loop/key -> failure already logged
	now     func() time.Time
	// registry, when set, replaces the client built from the cache Secret
	// (tests).
	registry *registryClient
}

// NewPrebuilds returns an empty Prebuilds.
func NewPrebuilds() *Prebuilds {
	return &Prebuilds{
		ready:   map[string]string{},
		latest:  map[string]string{},
		checked: map[string]time.Time{},
		failed:  map[string]time.Time{},
		logged:  map[string]bool{},
		now:     time.Now,
	}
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

// UseDevcontainer implements agent.DevcontainerPreparer: it makes this
// dispatcher's devcontainer Pods run the prebuilt image of treeKey when there
// is one, and starts its prebuild when there is not. Without Prebuilds,
// outside devcontainer mode, or for an empty treeKey (unknown), Pods build
// with envbuilder. A lookup failure is logged and also means envbuilder.
func (d *JobDispatcher) UseDevcontainer(ctx context.Context, treeKey string) {
	d.prebuiltImage = ""
	if d.Prebuilds == nil || !d.Devcontainer || treeKey == "" {
		return
	}
	image, err := d.Prebuilds.resolve(ctx, d, treeKey)
	if err != nil {
		slog.WarnContext(ctx, "prebuilt devcontainer image lookup failed; building with envbuilder",
			"component", "k8s", "loop", d.LoopName, "err", err)
		return
	}
	d.prebuiltImage = image
}

var _ agent.DevcontainerPreparer = (*JobDispatcher)(nil)

// prebuildKey is the full key of the loop's devcontainer image: the tree key
// plus every dispatcher setting that changes what envbuilder produces.
func (d *JobDispatcher) prebuildKey(treeKey string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		treeKey, d.envbuilderImage(), d.envbuilderCacheRepo(), d.WorkerImage,
	}, "\n")))
	return hex.EncodeToString(sum[:])[:20]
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

// PrebuildJobName is the Job that builds a loop's devcontainer image for key.
func PrebuildJobName(loop, key string) string {
	return SafeJobName("agentloop-prebuild", loop, key[:12])
}

func prebuildLabels(loop string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "agentloop-prebuild",
		"app.kubernetes.io/managed-by": "agentloop",
		"agentloop.io/loop":            loop,
	}
}

// resolve returns the prebuilt image of treeKey, or "" while there is none,
// starting or collecting the prebuild Job on the way.
func (p *Prebuilds) resolve(ctx context.Context, d *JobDispatcher, treeKey string) (string, error) {
	key := d.prebuildKey(treeKey)
	id := d.LoopName + "/" + key
	now := p.now()
	p.mu.Lock()
	if image, ok := p.ready[id]; ok {
		p.latest[d.LoopName] = image
		p.mu.Unlock()
		return image, nil
	}
	if last, ok := p.checked[id]; ok && now.Sub(last) < prebuildRecheck {
		p.mu.Unlock()
		return "", nil
	}
	p.checked[id] = now
	p.mu.Unlock()

	repo := d.envbuilderCacheRepo()
	tag := prebuildTag(d.LoopName, key)
	reg, err := p.registryFor(ctx, d)
	if err != nil {
		return "", err
	}
	digest, found, err := reg.Digest(ctx, repo, tag)
	if err != nil {
		return "", err
	}
	if found {
		return p.markReady(d.LoopName, id, repo+"@"+digest), nil
	}

	name := PrebuildJobName(d.LoopName, key)
	job, err := d.Client.GetJob(ctx, d.Namespace, name)
	if IsNotFound(err) {
		return "", p.startPrebuild(ctx, d, id, name)
	}
	if err != nil {
		return "", fmt.Errorf("get prebuild Job %s: %w", name, err)
	}
	switch prebuildOutcome(job.Status) {
	case "Complete":
		image, err := d.collectPrebuild(ctx, reg, name, repo, tag)
		if err != nil {
			return "", err
		}
		if err := d.Client.DeleteJob(ctx, d.Namespace, name); err != nil && !IsNotFound(err) {
			slog.WarnContext(ctx, "could not delete finished prebuild Job",
				"component", "k8s", "loop", d.LoopName, "job", name, "err", err)
		}
		slog.InfoContext(ctx, "prebuilt devcontainer image ready",
			"component", "k8s", "loop", d.LoopName, "job", name, "image", image)
		return p.markReady(d.LoopName, id, image), nil
	case "Failed":
		p.noteFailed(ctx, d, id, name)
		return "", nil
	default:
		return "", nil // still building
	}
}

func (p *Prebuilds) markReady(loop, id, image string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ready[id] = image
	p.latest[loop] = image
	delete(p.failed, id)
	delete(p.logged, id)
	return image
}

// startPrebuild creates the prebuild Job unless the last one failed less than
// prebuildRetry ago.
func (p *Prebuilds) startPrebuild(ctx context.Context, d *JobDispatcher, id, name string) error {
	p.mu.Lock()
	failedAt, failed := p.failed[id]
	p.mu.Unlock()
	if failed && p.now().Sub(failedAt) < prebuildRetry {
		return nil
	}
	job, err := d.buildPrebuildJob(ctx, name)
	if err != nil {
		return err
	}
	if err := d.Client.CreateJob(ctx, d.Namespace, job); err != nil && !IsConflict(err) {
		return fmt.Errorf("create prebuild Job %s: %w", name, err)
	}
	p.mu.Lock()
	delete(p.failed, id)
	delete(p.logged, id)
	p.mu.Unlock()
	slog.InfoContext(ctx, "started devcontainer prebuild",
		"component", "k8s", "loop", d.LoopName, "job", name)
	return nil
}

// noteFailed logs a failed prebuild once and deletes its Job after
// prebuildRetry, so the next lookup starts a fresh one.
func (p *Prebuilds) noteFailed(ctx context.Context, d *JobDispatcher, id, name string) {
	now := p.now()
	p.mu.Lock()
	failedAt, seen := p.failed[id]
	if !seen {
		failedAt = now
		p.failed[id] = now
	}
	logged := p.logged[id]
	p.logged[id] = true
	p.mu.Unlock()
	if !logged {
		slog.ErrorContext(ctx, "devcontainer prebuild failed; workers keep building with envbuilder until a retry succeeds",
			"component", "k8s", "loop", d.LoopName, "job", name, "retry_after", prebuildRetry)
	}
	if now.Sub(failedAt) >= prebuildRetry {
		if err := d.Client.DeleteJob(ctx, d.Namespace, name); err != nil && !IsNotFound(err) {
			slog.WarnContext(ctx, "could not delete failed prebuild Job",
				"component", "k8s", "loop", d.LoopName, "job", name, "err", err)
		}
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
// it.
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
// daemon tags and runs only what it pushed itself.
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
// image. Its Pod is the loop's devcontainer worker Pod with the agent's
// credentials taken out (as for an IDE workspace: no template Secrets, no
// host access, no convention Secrets) and the layer cache kept, since pushing
// is its purpose. Only the clone init container gets the RunStore token its
// credential helper needs to clone a private repo.
func (d *JobDispatcher) buildPrebuildJob(ctx context.Context, name string) (*Job, error) {
	env, err := workspaceEnv(d.podEnv())
	if err != nil {
		return nil, err
	}
	env.EnvbuilderCacheRepo = d.envbuilderCacheRepo()
	env.PrebuiltImage = ""
	run := podRun{
		Argv:    []string{"true"},
		Spec:    agent.StartSpec{CloneDir: workspaceCloneDir},
		Clone:   env.GRPC,
		Secrets: noConventionSecrets,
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
	backoff := int32(0)
	deadline := prebuildDeadline
	ttl := prebuildTTL
	labels := prebuildLabels(d.LoopName)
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
