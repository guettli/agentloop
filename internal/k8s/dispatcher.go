package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// DefaultEnvbuilderImage is the pinned coder/envbuilder image used for
// devcontainer worker mode when the dispatcher's EnvbuilderImage is empty.
const DefaultEnvbuilderImage = "ghcr.io/coder/envbuilder:1.3.0"

// devcontainerBuildMarginSecs is added to a devcontainer-mode Job's
// activeDeadlineSeconds to cover the in-Pod image build before the agent runs,
// so build time is not charged against the agent's own timeout budget.
const devcontainerBuildMarginSecs = 600

// JobDispatcher launches each agent run as its own batch/v1.Job and reports
// liveness by polling the Job's status. It is the K8s analogue of
// agent.LocalDispatcher (which forks acpx as a detached subprocess of the
// leader). Using one Job per run gives us per-run resource accounting,
// per-run logs (kubectl logs job/<name>), and a clean kill signal (just
// delete the Job).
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

	// Devcontainer turns on devcontainer worker mode: container[0] is replaced
	// with coder/envbuilder, which builds the repo's .devcontainer/devcontainer.json
	// in-cluster and runs the agentloop worker inside the result. See
	// overlayDevcontainerWorker.
	Devcontainer bool

	// EnvbuilderImage is the coder/envbuilder image used in devcontainer mode.
	// Empty falls back to DefaultEnvbuilderImage.
	EnvbuilderImage string

	// PollInterval bounds how often Live polls the API server. The default
	// (3s) keeps watchStartup snappy without hammering the API.
	PollInterval time.Duration

	// Now is the clock (tests).
	Now func() time.Time

	// liveCache memoises Live() lookups for a short window so a busy
	// watchStartup poll loop does not flood the API server. The cache key is
	// the Job name (lock.Info.Match).
	liveCache *liveCache
}

// NewJobDispatcher wires a JobDispatcher with the operator-supplied template.
// The template is fetched once at scheduler startup so a misconfigured
// ConfigMap fails fast rather than on first dispatch.
func NewJobDispatcher(ctx context.Context, client *Client, namespace, loopName, templateConfigMap, agentloopBinary, workerImage string, devcontainer bool) (*JobDispatcher, error) {
	tmpl, err := loadJobTemplate(ctx, client, namespace, templateConfigMap)
	if err != nil {
		return nil, fmt.Errorf("k8s: load job template %s/%s: %w", namespace, templateConfigMap, err)
	}
	return &JobDispatcher{
		Client:          client,
		Namespace:       namespace,
		LoopName:        loopName,
		Template:        tmpl,
		AgentloopBinary: agentloopBinary,
		WorkerImage:     workerImage,
		Devcontainer:    devcontainer,
		PollInterval:    3 * time.Second,
		liveCache:       newLiveCache(),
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
// returned lock.Info carries the Job name (in Match) and the namespace (in
// Start as an opaque int64 — re-used here to remember the namespace identifier
// in a value-typed lock, no separate state needed).
func (d *JobDispatcher) Start(ctx context.Context, issue agent.Issue, spec agent.StartSpec) (lock.Info, error) {
	if d.Template == nil {
		return lock.Info{}, errors.New("k8s: dispatcher has no PodSpec template")
	}
	jobName := SafeJobName("agentloop", d.LoopName,
		fmt.Sprintf("issue-%d", issue.Number),
		filepath.Base(filepath.Dir(spec.PromptPath)))

	// Stage the loop's acpx-config next to the rendered prompt on the shared
	// volume so the worker can load it with --acpx-config. The worker Pod does
	// not have the loop config tree mounted, so without this it cannot locate
	// the acpx-config (the --loop fallback only works in the leader). See
	// run-issue: "the worker reads the acpx-config that the leader copied
	// alongside the prompt".
	acpxConfigPath, err := agent.WriteConfig(filepath.Dir(spec.PromptPath), spec.Config)
	if err != nil {
		return lock.Info{}, fmt.Errorf("k8s: stage acpx-config for worker: %w", err)
	}

	var podSpec PodSpec
	if d.Devcontainer {
		podSpec = overlayDevcontainerWorker(d.Template, d.AgentloopBinary, d.envbuilderImage(), d.WorkerImage, acpxConfigPath, issue, spec)
	} else {
		podSpec = overlayWorkerCommand(d.Template, d.AgentloopBinary, d.WorkerImage, acpxConfigPath, issue, spec)
	}
	timeoutSecs := int64(spec.Config.Timeout)
	if timeoutSecs <= 0 {
		timeoutSecs = 1800
	}
	// Add a small margin so Kubernetes' kill is the rare outer edge case,
	// not the routine outcome — agentloop's own Timeout watchdog should
	// catch the issue first.
	timeoutSecs += 60
	// Devcontainer mode builds the image inside the Pod before the agent even
	// starts; that build time would otherwise eat into the agent's run budget,
	// so give the Job a larger margin to cover the first-run build.
	if d.Devcontainer {
		timeoutSecs += devcontainerBuildMarginSecs
	}
	ttl := int32(3600)
	backoff := int32(0)
	job := &Job{
		Metadata: ObjectMeta{Name: jobName, Namespace: d.Namespace},
		Spec: JobSpec{
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &timeoutSecs,
			TTLSecondsAfterFinished: &ttl,
			Template: PodTemplateSpec{
				Metadata: ObjectMetaLabels{
					ObjectMeta: ObjectMeta{Name: jobName},
					Labels: map[string]string{
						"app.kubernetes.io/name":       "agentloop-worker",
						"app.kubernetes.io/managed-by": "agentloop",
						"agentloop.io/loop":            d.LoopName,
						"agentloop.io/issue":           strconv.Itoa(issue.Number),
					},
				},
				Spec: podSpec,
			},
		},
	}
	if err := d.Client.CreateJob(ctx, d.Namespace, job); err != nil {
		return lock.Info{}, err
	}
	// Surface the Job name so an operator reading the leader log can jump
	// straight to `kubectl logs job/<name>` instead of guessing the SafeJobName
	// hash.
	log.Printf("k8s: dispatched worker job=%s loop=%s issue=%d", jobName, d.LoopName, issue.Number)
	return lock.Info{Match: jobName}, nil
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
		log.Printf("k8s: live(%s): %v", info.Match, err)
		return false
	}
	live := !job.Status.Done() && job.Status.Failed == 0
	// A Job that has succeeded or failed is no longer live; everything else
	// (active Pods, pending scheduling, even Init phases) we treat as live so
	// finish() does not race to read output.json while the worker is still
	// writing it.
	d.cacheLive(info.Match, live)
	return live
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

// overlayWorkerCommand returns a copy of base with the first container's
// command + args set to "agentloop run-issue …" and the per-issue env added.
// When workerImage is non-empty it also replaces container[0].image (the
// per-loop override); otherwise the template's image is kept. Everything else
// (volumes, securityContext, resources, env_from, imagePullSecrets, …) is left
// untouched so the operator's PodSpec is the source of truth.
func overlayWorkerCommand(base PodSpec, binary, workerImage, acpxConfigPath string, issue agent.Issue, spec agent.StartSpec) PodSpec {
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
	if workerImage != "" {
		c0["image"] = workerImage
	}
	c0["command"] = []string{binary}
	c0["args"] = runIssueArgs(issue, spec, acpxConfigPath)
	envs, _ := c0["env"].([]any)
	c0["env"] = append(envs, issueEnv(issue)...)
	containers[0] = c0
	clone["containers"] = containers
	return clone
}

// overlayDevcontainerWorker is the devcontainer-mode counterpart of
// overlayWorkerCommand. Instead of running the agentloop binary directly, it
// turns container[0] into coder/envbuilder: envbuilder reads
// <CloneDir>/.devcontainer/devcontainer.json, builds it in-cluster (daemonless,
// kaniko-style) into the container's own root filesystem, then execs the
// agentloop worker inside the built environment. The agentloop binary, mounted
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
func overlayDevcontainerWorker(base PodSpec, binary, envbuilderImage, fallbackImage, acpxConfigPath string, issue agent.Issue, spec agent.StartSpec) PodSpec {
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

	home := envValue(c0["env"], "HOME")
	c0["image"] = envbuilderImage
	// envbuilder is the image entrypoint; a command/args overlay would replace
	// it and skip the build, so make sure neither is set.
	delete(c0, "command")
	delete(c0, "args")
	// The build writes the rootfs over "/", which requires root.
	c0["securityContext"] = map[string]any{"runAsUser": int64(0)}

	// The init script runs as `/bin/sh -c <script>` inside the built image.
	var script strings.Builder
	if home != "" {
		script.WriteString("export HOME=" + shellQuote(home) + "; ")
	}
	script.WriteString("exec " + shellJoin(append([]string{binary}, runIssueArgs(issue, spec, acpxConfigPath)...)))

	envs, _ := c0["env"].([]any)
	envs = append(envs, issueEnv(issue)...)
	envs = append(envs,
		envVar("ENVBUILDER_WORKSPACE_FOLDER", spec.CloneDir),
		envVar("ENVBUILDER_INIT_COMMAND", "/bin/sh"),
		envVar("ENVBUILDER_INIT_SCRIPT", script.String()),
	)
	if fallbackImage != "" {
		envs = append(envs, envVar("ENVBUILDER_FALLBACK_IMAGE", fallbackImage))
	}
	c0["env"] = envs
	containers[0] = c0
	clone["containers"] = containers
	return clone
}

// envbuilderImage returns the configured envbuilder image or the pinned default.
func (d *JobDispatcher) envbuilderImage() string {
	if d.EnvbuilderImage != "" {
		return d.EnvbuilderImage
	}
	return DefaultEnvbuilderImage
}

// runIssueArgs is the shared "run-issue" argument vector for both worker modes.
// When acpxConfigPath is non-empty it appends --acpx-config so the worker can
// load the loop's acpx-config staged on the shared volume (the worker Pod has
// no loop config tree mounted, so the --loop fallback only works in the leader).
func runIssueArgs(issue agent.Issue, spec agent.StartSpec, acpxConfigPath string) []string {
	args := []string{
		"run-issue",
		"--issue", strconv.Itoa(issue.Number),
		"--session", spec.Session,
		"--clone-dir", spec.CloneDir,
		"--prompt", spec.PromptPath,
		"--output", spec.OutputPath,
		"--stderr", spec.StderrPath,
	}
	if acpxConfigPath != "" {
		args = append(args, "--acpx-config", acpxConfigPath)
	}
	return args
}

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

// PodNamespace reads the in-pod service account namespace. It is a thin
// helper used by the scheduler subcommand so callers don't need to handle the
// well-known path themselves.
func PodNamespace() (string, error) {
	b, err := os.ReadFile(serviceAccountPath + "/namespace")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}
