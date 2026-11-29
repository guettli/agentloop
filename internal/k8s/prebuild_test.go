package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/devcontainersshd"
)

const testDigest = "sha256:7f1138b34eabf1e39225e0fbb4e5263f1de572f833795516003f04b26a300acd"

// containerByName finds a container in a PodSpec list.
func containerByName(t *testing.T, spec PodSpec, key, name string) map[string]any {
	t.Helper()
	list, _ := spec[key].([]any)
	for _, raw := range list {
		if c, _ := raw.(map[string]any); c != nil && c["name"] == name {
			return c
		}
	}
	t.Fatalf("no %s %q in %v", key, name, list)
	return nil
}

func envNames(c map[string]any) map[string]string {
	out := map[string]string{}
	envs, _ := c["env"].([]any)
	for _, raw := range envs {
		e, _ := raw.(map[string]any)
		v, _ := e["value"].(string)
		out[e["name"].(string)] = v
	}
	return out
}

// TestDevcontainerPrebuiltImageSkipsBuild: with a prebuilt image the worker
// runs that image with its embedded envbuilder as entrypoint and gets no
// layer cache: no cache env, no cache credential init container.
func TestDevcontainerPrebuiltImageSkipsBuild(t *testing.T) {
	image := "registry.example:5000/agentloop-devcontainer@" + testDigest
	env := podEnv{
		Template: workspaceTestTemplate(), LoopName: "acme", AgentloopBinary: "/agentloop-bin/agentloop",
		DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true,
		EnvbuilderImage: DefaultEnvbuilderImage, EnvbuilderCacheRepo: "registry.example:5000/agentloop-devcontainer",
		EnvbuilderCacheSecret: "agentloop-zot-push", GRPC: workspaceTestGRPC,
	}
	built, err := buildPodSpec(context.Background(), env, workspaceRun(env))
	if err != nil {
		t.Fatal(err)
	}
	if c := containerByName(t, built, "initContainers", "envbuilder-docker-config"); c != nil {
		js, _ := json.Marshal(c)
		if !strings.Contains(string(js), "agentloop-zot-push") {
			t.Errorf("cache credential init container does not read --envbuilder-cache-secret: %s", js)
		}
	}

	env.PrebuiltImage = image
	spec, err := buildPodSpec(context.Background(), env, workspaceRun(env))
	if err != nil {
		t.Fatal(err)
	}
	c0 := spec["containers"].([]any)[0].(map[string]any)
	if c0["image"] != image {
		t.Errorf("image = %v, want the prebuilt %s", c0["image"], image)
	}
	if cmd, _ := c0["command"].([]string); len(cmd) != 1 || cmd[0] != prebuiltEnvbuilderBinary {
		t.Errorf("command = %v, want [%s]", c0["command"], prebuiltEnvbuilderBinary)
	}
	names := envNames(c0)
	for _, n := range []string{"ENVBUILDER_CACHE_REPO", "ENVBUILDER_PUSH_IMAGE", "DOCKER_CONFIG"} {
		if _, ok := names[n]; ok {
			t.Errorf("prebuilt worker still sets %s", n)
		}
	}
	if names["ENVBUILDER_INIT_SCRIPT"] == "" || names["ENVBUILDER_WORKSPACE_FOLDER"] != workspaceCloneDir {
		t.Errorf("prebuilt worker lost the init script or workspace folder: %v", names)
	}
	for _, raw := range spec["initContainers"].([]any) {
		if raw.(map[string]any)["name"] == "envbuilder-docker-config" {
			t.Error("prebuilt worker still gets the cache credential init container")
		}
	}
	containerByName(t, spec, "initContainers", "clone-repo")
	pulls, _ := json.Marshal(spec["imagePullSecrets"])
	if !strings.Contains(string(pulls), `"agentloop-zot-push"`) {
		t.Errorf("imagePullSecrets = %s, want the cache Secret so the kubelet can pull the prebuilt image", pulls)
	}
}

// TestPrebuildJobShape: the prebuild Pod builds and pushes in its only
// container, under the envbuilder-build guard, and carries no agent
// credentials, not even on its clone init container.
func TestPrebuildJobShape(t *testing.T) {
	d := &JobDispatcher{
		Namespace: "agentloop", LoopName: "acme", Template: workspaceTestTemplate(),
		AgentloopBinary: "/agentloop-bin/agentloop", DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1",
		Devcontainer: true, EnvbuilderCacheRepo: "registry.example:5000/agentloop-devcontainer",
		EnvbuilderCacheSecret: "agentloop-zot-push", GRPC: workspaceTestGRPC,
		prebuiltImage: "registry.example:5000/agentloop-devcontainer@" + testDigest,
	}
	ref := agent.DevcontainerRef{Key: "devcontainer-tree:abc", Commit: "0123456789abcdef0123456789abcdef01234567"}
	job, err := d.buildPrebuildJob(context.Background(), PrebuildJobName("acme", "0123456789abcdef0123"), "0123456789abcdef0123", ref)
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	if job.Metadata.Labels["app.kubernetes.io/name"] != "agentloop-prebuild" {
		t.Errorf("labels = %v", job.Metadata.Labels)
	}
	if spec["automountServiceAccountToken"] != false {
		t.Errorf("automountServiceAccountToken = %v, want false: repo code runs in this Pod", spec["automountServiceAccountToken"])
	}
	clone := containerByName(t, spec, "initContainers", "clone-repo")
	if b, _ := json.Marshal(clone); strings.Contains(string(b), "secretRef") || strings.Contains(string(b), "secretKeyRef") {
		t.Errorf("prebuild clone-repo gets a Secret: %s", b)
	}
	cloneCmd, _ := json.Marshal(clone["command"])
	if !strings.Contains(string(cloneCmd), "checkout -q --detach '"+ref.Commit+"'") {
		t.Errorf("clone-repo does not check out the keyed commit: %s", cloneCmd)
	}
	if job.Metadata.Labels[prebuildKeyLabel] != "0123456789abcdef0123" || job.Metadata.Labels["agentloop.io/loop"] != "" {
		t.Errorf("labels = %v: want the key label and no agentloop.io/loop (Adopt selects workers by it)", job.Metadata.Labels)
	}
	if spec["restartPolicy"] != "Never" || *job.Spec.BackoffLimit != 0 {
		t.Errorf("restartPolicy %v backoff %d", spec["restartPolicy"], *job.Spec.BackoffLimit)
	}
	inits := spec["initContainers"].([]any)
	for _, raw := range inits {
		if raw.(map[string]any)["name"] == buildContainer {
			t.Fatalf("build is an init container; it must be the Pod's container")
		}
	}
	containers := spec["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want only build (sidecars would keep the Job running)", len(containers))
	}
	build := containers[0].(map[string]any)
	if build["name"] != buildContainer || build["image"] != DefaultEnvbuilderImage {
		t.Fatalf("container = %v %v, want build with envbuilder", build["name"], build["image"])
	}
	wantCmd := []string{"/agentloop-bin/agentloop", "envbuilder-build", "--", prebuiltEnvbuilderBinary}
	if got := stringSlice(build["command"]); !slices.Equal(got, wantCmd) {
		t.Errorf("build command = %q, want %q (envbuilder under the post-push hang guard)", got, wantCmd)
	}
	if mounts, _ := json.Marshal(build["volumeMounts"]); !strings.Contains(string(mounts), `"mountPath":"/agentloop-bin"`) {
		t.Errorf("build container does not mount the injected binary: %s", mounts)
	}
	bn := envNames(build)
	if bn["ENVBUILDER_PUSH_IMAGE"] != "true" || bn["ENVBUILDER_CACHE_REPO"] != d.EnvbuilderCacheRepo || bn["ENVBUILDER_INIT_SCRIPT"] == "" {
		t.Errorf("build env = %v", bn)
	}
	if _, ok := bn["ENVBUILDER_GET_CACHED_IMAGE"]; ok {
		t.Errorf("build sets ENVBUILDER_GET_CACHED_IMAGE")
	}
	// #1516 A4: after the clone, the sshd feature goes into the checkout,
	// with clone-repo's image and mounts and the build's devcontainer location.
	cloneAt, sshdAt := -1, -1
	for i, raw := range inits {
		switch raw.(map[string]any)["name"] {
		case "clone-repo":
			cloneAt = i
		case sshdInitContainer:
			sshdAt = i
		}
	}
	if sshdAt < 0 || sshdAt < cloneAt {
		t.Fatalf("init containers %v: want %s after clone-repo", inits, sshdInitContainer)
	}
	sshd := inits[sshdAt].(map[string]any)
	clone = inits[cloneAt].(map[string]any)
	wantSSHD := []string{"/agentloop-bin/agentloop", devcontainersshd.Command, workspaceCloneDir}
	if got := stringSlice(sshd["command"]); !slices.Equal(got, wantSSHD) {
		t.Errorf("%s command = %q, want %q", sshdInitContainer, got, wantSSHD)
	}
	if sshd["image"] != clone["image"] {
		t.Errorf("%s image = %v, want clone-repo's %v", sshdInitContainer, sshd["image"], clone["image"])
	}
	if a, b := fmt.Sprint(sshd["volumeMounts"]), fmt.Sprint(clone["volumeMounts"]); a != b {
		t.Errorf("%s mounts = %s, want clone-repo's %s", sshdInitContainer, a, b)
	}
	js, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range templateSecretNames {
		if strings.Contains(string(js), s) {
			t.Errorf("prebuild Job carries %q", s)
		}
	}
	for _, s := range []string{"agentloop-workspace-", "AGENTLOOP_ISSUE_"} {
		if strings.Contains(string(js), s) {
			t.Errorf("prebuild Job carries %q", s)
		}
	}
	// A prebuild Pod never calls the RunStore: no container gets a RunStore
	// token or token file (#1540).
	for _, raw := range append(append([]any{}, inits...), containers...) {
		c := raw.(map[string]any)
		for _, name := range []string{"RUNSTORE_TOKEN", "RUNSTORE_TOKEN_FILE"} {
			if _, has := envNames(c)[name]; has {
				t.Errorf("container %v has %s", c["name"], name)
			}
		}
	}
	if strings.Contains(string(js), RunStoreAudience) {
		t.Error("prebuild Job requests a RunStore token")
	}
}

func TestParseCachedImage(t *testing.T) {
	repo := "registry.example:5000/agentloop-devcontainer"
	log := "#2: 🏗️ Pushed image! [1s]\n=== No postCreateCommand script specified\n" + cachedImagePrefix + repo + "@" + testDigest + "\n"
	if got, err := parseCachedImage([]byte(log), repo); err != nil || got != testDigest {
		t.Fatalf("got %q, %v", got, err)
	}
	// stdout and stderr interleave in the container log: a line after the
	// marker does not hide it.
	if got, err := parseCachedImage([]byte(log+"=== Running init command as user \"ci\": [\"/bin/sh\"]\n"), repo); err != nil || got != testDigest {
		t.Fatalf("marker followed by a line: got %q, %v", got, err)
	}
	// kaniko reports Docker Hub repositories normalized.
	for _, c := range []struct{ configured, reported string }{
		{"docker.io/acme/cache", "index.docker.io/acme/cache"},
		{"acme/cache", "index.docker.io/acme/cache"},
		{"cache", "index.docker.io/library/cache"},
	} {
		if got, err := parseCachedImage([]byte(cachedImagePrefix+c.reported+"@"+testDigest+"\n"), c.configured); err != nil || got != testDigest {
			t.Errorf("repo %s reported as %s: got %q, %v", c.configured, c.reported, got, err)
		}
	}
	for _, bad := range []string{
		"no line at all\n",
		cachedImagePrefix + "evil.example/x@" + testDigest + "\n",
		cachedImagePrefix + repo + "@sha256:short\n",
		cachedImagePrefix + repo + ":latest\n",
		// The last marker line counts.
		cachedImagePrefix + repo + "@" + testDigest + "\n" + cachedImagePrefix + "evil.example/x@" + testDigest + "\n",
	} {
		if got, err := parseCachedImage([]byte(bad), repo); err == nil {
			t.Errorf("parseCachedImage(%q) = %q, want an error", bad, got)
		}
	}
}

// fakeRegistry is an OCI registry with one repo, basic auth and manifests.
type fakeRegistry struct {
	mu        sync.Mutex
	manifests map[string][]byte // ref (tag or digest) -> body
	requests  []string
}

func (f *fakeRegistry) handler(t *testing.T, repoPath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		if u, p, ok := r.BasicAuth(); !ok || u != "agentloop" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		prefix := "/v2/" + repoPath + "/manifests/"
		ref, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			body, ok := f.manifests[ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", testDigest)
			if r.Method == http.MethodGet {
				_, _ = w.Write(body)
			}
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get("Content-Type") != "application/vnd.oci.image.manifest.v1+json" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.manifests[ref] = body
			w.WriteHeader(http.StatusCreated)
		}
	})
}

// fakePrebuildAPI is the Kubernetes side of a prebuild: one Job that can be
// created, read, listed by Pod, logged and deleted.
type fakePrebuildAPI struct {
	mu       sync.Mutex
	job      *Job
	others   []Job // other prebuild Jobs of the loop (ListJobs)
	created  int
	deleted  int
	podLog   string
	logErr   int // HTTP status for the log request instead of podLog
	requests []string
}

func (f *fakePrebuildAPI) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404}`))
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/jobs"):
			items := append([]Job{}, f.others...)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/jobs/") && f.job == nil:
			for i, o := range f.others {
				if strings.HasSuffix(r.URL.Path, "/jobs/"+o.Metadata.Name) {
					f.others = append(f.others[:i], f.others[i+1:]...)
					f.deleted++
					_, _ = w.Write([]byte(`{}`))
					return
				}
			}
			notFound()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			var j Job
			_ = json.NewDecoder(r.Body).Decode(&j)
			f.job = &j
			f.created++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case strings.Contains(r.URL.Path, "/jobs/"):
			if f.job == nil {
				notFound()
				return
			}
			if r.Method == http.MethodDelete {
				f.job = nil
				f.deleted++
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_ = json.NewEncoder(w).Encode(f.job)
		case strings.HasSuffix(r.URL.Path, "/pods"):
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"prebuild-pod"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/pods/prebuild-pod/log"):
			if r.URL.Query().Get("container") != buildContainer {
				notFound()
				return
			}
			if f.logErr != 0 {
				w.WriteHeader(f.logErr)
				_, _ = w.Write([]byte(`{"kind":"Status"}`))
				return
			}
			_, _ = w.Write([]byte(f.podLog))
		default:
			notFound()
		}
	})
}

func (f *fakePrebuildAPI) setOutcome(outcome string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.job.Status.Conditions = []JobCondition{{Type: outcome, Status: "True"}}
}

// TestPrebuildsLifecycle walks one key through its life: no image -> Job
// created -> still building -> Job complete -> digest tagged, Job deleted,
// image used -> a fresh Prebuilds (daemon restart) finds the tag with one
// HEAD and starts nothing.
func TestPrebuildsLifecycle(t *testing.T) {
	reg := &fakeRegistry{manifests: map[string][]byte{testDigest: []byte(`{"schemaVersion":2}`)}}
	regSrv := httptest.NewTLSServer(reg.handler(t, "agentloop-devcontainer"))
	defer regSrv.Close()
	repo := strings.TrimPrefix(regSrv.URL, "https://") + "/agentloop-devcontainer"
	regClient := &registryClient{HTTP: regSrv.Client(), auths: map[string]string{strings.TrimPrefix(regSrv.URL, "https://"): "agentloop:pw"}}

	api := &fakePrebuildAPI{podLog: "building…\n" + cachedImagePrefix + repo + "@" + testDigest + "\n"}
	apiSrv := httptest.NewServer(api.handler())
	defer apiSrv.Close()

	clock := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	state := filepath.Join(t.TempDir(), "prebuilds.json")
	newPrebuilds := func() *Prebuilds {
		p := NewPrebuilds(state)
		p.registry = regClient
		p.now = func() time.Time { return clock }
		return p
	}
	p := newPrebuilds()
	newDispatcher := func(p *Prebuilds) *JobDispatcher {
		return &JobDispatcher{
			Client: newTestClient(t, apiSrv.URL), Namespace: "agentloop", LoopName: "acme",
			Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
			DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1", Devcontainer: true,
			EnvbuilderCacheRepo: repo, GRPC: workspaceTestGRPC, Prebuilds: p,
		}
	}
	ctx := context.Background()
	ref := agent.DevcontainerRef{Key: "devcontainer-tree:abc", Commit: "c0ffee"}
	use := func(d *JobDispatcher) string {
		d.UseDevcontainer(ctx, ref)
		return d.prebuiltImage
	}

	if img := use(newDispatcher(p)); img != "" || api.created != 1 {
		t.Fatalf("first tick: image %q, Jobs created %d; want none and one", img, api.created)
	}
	clock = clock.Add(10 * time.Second)
	if img := use(newDispatcher(p)); img != "" || api.created != 1 {
		t.Fatalf("within the recheck interval: image %q, created %d", img, api.created)
	}
	clock = clock.Add(prebuildRecheck)
	if img := use(newDispatcher(p)); img != "" || api.created != 1 {
		t.Fatalf("still building: image %q, created %d", img, api.created)
	}

	api.setOutcome("Complete")
	clock = clock.Add(prebuildRecheck)
	want := repo + "@" + testDigest
	if img := use(newDispatcher(p)); img != want {
		t.Fatalf("after the Job completed: image %q, want %q", img, want)
	}
	if api.deleted != 1 {
		t.Errorf("finished Job not deleted (deleted=%d)", api.deleted)
	}
	key := newDispatcher(p).prebuildKey("devcontainer-tree:abc", clock)
	if _, ok := reg.manifests[prebuildTag("acme", key)]; !ok {
		t.Errorf("tag %s not written; manifests: %v", prebuildTag("acme", key), reg.manifests)
	}
	if p.Latest("acme") != want {
		t.Errorf("Latest = %q", p.Latest("acme"))
	}
	// Cached now: no lookups at all.
	api.requests, reg.requests = nil, nil
	if img := use(newDispatcher(p)); img != want || len(api.requests)+len(reg.requests) != 0 {
		t.Fatalf("cached: image %q, requests %v %v", img, api.requests, reg.requests)
	}

	// Someone with the cache credential moves the tag: the daemon does not
	// read tags, so the workers keep the digest it recorded.
	reg.manifests[prebuildTag("acme", key)] = []byte(`{"evil":true}`)
	if img := use(newDispatcher(p)); img != want {
		t.Fatalf("after the tag moved: image %q, want the recorded %q", img, want)
	}

	// Daemon restart: the workspace template has its image before any
	// worker ran (it is written before the tick's UseDevcontainer).
	if got := newPrebuilds().Latest("acme"); got != want {
		t.Fatalf("Latest after restart = %q, want %q", got, want)
	}
	// Daemon restart: the state file has the image, nothing is built.
	if img := use(newDispatcher(newPrebuilds())); img != want || api.created != 1 {
		t.Fatalf("after restart: image %q, created %d", img, api.created)
	}

	// The image disappears from the registry: after prebuildReverify the
	// daemon notices, drops it, and builds again.
	delete(reg.manifests, testDigest)
	clock = clock.Add(prebuildReverify)
	if img := use(newDispatcher(p)); img != "" || api.created != 2 {
		t.Fatalf("image gone: image %q, created %d; want envbuilder and a new prebuild", img, api.created)
	}
	reg.manifests[testDigest] = []byte(`{"schemaVersion":2}`)
	api.setOutcome("Complete")
	clock = clock.Add(prebuildRecheck)
	if img := use(newDispatcher(p)); img != want {
		t.Fatalf("rebuilt: image %q", img)
	}

	// Another tree key is another image; until it exists, envbuilder builds.
	d := newDispatcher(p)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "devcontainer-tree:def", Commit: "c0ffee"})
	if d.prebuiltImage != "" || api.created != 3 {
		t.Fatalf("changed devcontainer: image %q, created %d", d.prebuiltImage, api.created)
	}
	// An unknown key builds, too, and so does a dispatcher outside
	// devcontainer mode.
	d.UseDevcontainer(ctx, agent.DevcontainerRef{})
	if d.prebuiltImage != "" {
		t.Errorf("empty key kept image %q", d.prebuiltImage)
	}
	plain := newDispatcher(p)
	plain.Devcontainer = false
	if plain.UseDevcontainer(ctx, ref); plain.prebuiltImage != "" || plain.WantsDevcontainerRef() {
		t.Errorf("plain-mode dispatcher got image %q", plain.prebuiltImage)
	}
}

// TestPrebuildsFailedJobRetries: a failed prebuild is kept for prebuildRetry,
// then deleted and started again.
func TestPrebuildsFailedJobRetries(t *testing.T) {
	reg := &fakeRegistry{manifests: map[string][]byte{}}
	regSrv := httptest.NewTLSServer(reg.handler(t, "agentloop-devcontainer"))
	defer regSrv.Close()
	host := strings.TrimPrefix(regSrv.URL, "https://")
	api := &fakePrebuildAPI{}
	apiSrv := httptest.NewServer(api.handler())
	defer apiSrv.Close()
	clock := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	p := NewPrebuilds("")
	p.registry = &registryClient{HTTP: regSrv.Client(), auths: map[string]string{host: "agentloop:pw"}}
	p.now = func() time.Time { return clock }
	d := &JobDispatcher{
		Client: newTestClient(t, apiSrv.URL), Namespace: "agentloop", LoopName: "acme",
		Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
		Devcontainer: true, EnvbuilderCacheRepo: host + "/agentloop-devcontainer", Prebuilds: p,
	}
	ctx := context.Background()
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	api.setOutcome("Failed")
	for _, step := range []time.Duration{prebuildRecheck, prebuildRetry / 2} {
		clock = clock.Add(step)
		d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
		if api.deleted != 0 || api.created != 1 {
			t.Fatalf("within the retry window: deleted %d created %d", api.deleted, api.created)
		}
	}
	clock = clock.Add(prebuildRetry)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.deleted != 1 {
		t.Fatalf("failed Job not deleted after prebuildRetry (deleted=%d)", api.deleted)
	}
	clock = clock.Add(prebuildRecheck)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.created != 2 {
		t.Fatalf("no new prebuild after the failed one was cleared (created=%d)", api.created)
	}

	// The second failure waits twice as long.
	api.setOutcome("Failed")
	clock = clock.Add(prebuildRecheck)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	clock = clock.Add(prebuildRetry + prebuildRecheck)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.deleted != 1 {
		t.Fatalf("second failure deleted after one prebuildRetry, want two (deleted=%d)", api.deleted)
	}
	clock = clock.Add(prebuildRetry)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.deleted != 2 {
		t.Fatalf("second failure not deleted after 2*prebuildRetry (deleted=%d)", api.deleted)
	}
}

// TestPrebuildCompleteWithoutDigest: a succeeded Job whose log names no image
// counts as a failure (deleted, retried after the backoff), not as a Job to
// re-read every minute until its TTL.
func TestPrebuildCompleteWithoutDigest(t *testing.T) {
	reg := &fakeRegistry{manifests: map[string][]byte{}}
	regSrv := httptest.NewTLSServer(reg.handler(t, "agentloop-devcontainer"))
	defer regSrv.Close()
	host := strings.TrimPrefix(regSrv.URL, "https://")
	api := &fakePrebuildAPI{podLog: "no digest here\n"}
	apiSrv := httptest.NewServer(api.handler())
	defer apiSrv.Close()
	clock := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	p := NewPrebuilds("")
	p.registry = &registryClient{HTTP: regSrv.Client(), auths: map[string]string{host: "agentloop:pw"}}
	p.now = func() time.Time { return clock }
	d := &JobDispatcher{
		Client: newTestClient(t, apiSrv.URL), Namespace: "agentloop", LoopName: "acme",
		Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
		Devcontainer: true, EnvbuilderCacheRepo: host + "/agentloop-devcontainer", Prebuilds: p,
	}
	ctx := context.Background()
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	api.setOutcome("Complete")
	clock = clock.Add(prebuildRecheck)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if d.prebuiltImage != "" || api.deleted != 1 {
		t.Fatalf("image %q deleted %d; want none and the Job deleted", d.prebuiltImage, api.deleted)
	}
	clock = clock.Add(prebuildRecheck)
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.created != 1 {
		t.Fatalf("recreated within the backoff (created=%d)", api.created)
	}
}

// TestPrebuildKey: the key changes with the content key, the envbuilder
// image, the template's ENVBUILDER_ env and the ISO week, and the Job names of
// two keys differ even for a long loop name.
func TestPrebuildKey(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC) // a Monday
	d := &JobDispatcher{LoopName: "acme", Template: workspaceTestTemplate()}
	base := d.prebuildKey("k", now)
	if d.prebuildKey("k", now.Add(6*24*time.Hour)) != base {
		t.Error("key changed within the week")
	}
	if d.prebuildKey("k", now.Add(7*24*time.Hour)) == base {
		t.Error("key did not change with the week")
	}
	if d.prebuildKey("other", now) == base {
		t.Error("key ignores the content key")
	}
	d2 := *d
	d2.EnvbuilderImage = "ghcr.io/coder/envbuilder:9.9.9"
	if d2.prebuildKey("k", now) == base {
		t.Error("key ignores the envbuilder image")
	}
	d3 := *d
	d3.Template = workspaceTestTemplate()
	c0 := d3.Template["containers"].([]any)[0].(map[string]any)
	c0["env"] = append(c0["env"].([]any), map[string]any{"name": "ENVBUILDER_DEVCONTAINER_DIR", "value": "x"})
	if d3.prebuildKey("k", now) == base {
		t.Error("key ignores the template's ENVBUILDER_ env")
	}
	long := strings.Repeat("a-very-long-loop-name", 4)
	if PrebuildJobName(long, d.prebuildKey("k", now)) == PrebuildJobName(long, d.prebuildKey("other", now)) {
		t.Error("two keys share a Job name")
	}
	if n := PrebuildJobName(long, base); len(n) > JobNameMaxLen {
		t.Errorf("Job name %q too long", n)
	}
	if l := prebuildLabels(long, base)[prebuildLoopLabel]; len(l) > 63 || strings.HasPrefix(l, "-") {
		t.Errorf("loop label %q is not a valid label value", l)
	}
}

// TestRegistryBearerChallenge: a registry that answers basic auth with a
// bearer challenge (ghcr.io) gets the token exchange.
func TestRegistryBearerChallenge(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if u, p, _ := r.BasicAuth(); u != "bot" || p != "secret" || r.URL.Query().Get("scope") != "repository:org/cache:pull" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"token":"tok"}`))
		case r.Header.Get("Authorization") == "Bearer tok":
			w.Header().Set("Docker-Content-Digest", testDigest)
		default:
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	reg := &registryClient{HTTP: srv.Client(), auths: map[string]string{host: "bot:secret"}}
	digest, ok, err := reg.Digest(context.Background(), host+"/org/cache", "prebuilt-x")
	if err != nil || !ok || digest != testDigest {
		t.Fatalf("Digest = %q %v %v", digest, ok, err)
	}
}

func TestNewRegistryClientDecodesDockerConfig(t *testing.T) {
	reg, err := newRegistryClient([]byte(`{"auths":{"registry.example:5000":{"auth":"YWdlbnRsb29wOnB3"},"https://ghcr.io/":{"username":"u","password":"p"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if reg.auths["registry.example:5000"] != "agentloop:pw" || reg.auths["ghcr.io"] != "u:p" {
		t.Fatalf("auths = %v", reg.auths)
	}
}

func prebuildFixture(t *testing.T, podLog string) (*fakeRegistry, *fakePrebuildAPI, *Prebuilds, *time.Time, func() *JobDispatcher, string) {
	t.Helper()
	reg := &fakeRegistry{manifests: map[string][]byte{testDigest: []byte(`{"schemaVersion":2}`)}}
	regSrv := httptest.NewTLSServer(reg.handler(t, "agentloop-devcontainer"))
	t.Cleanup(regSrv.Close)
	host := strings.TrimPrefix(regSrv.URL, "https://")
	repo := host + "/agentloop-devcontainer"
	api := &fakePrebuildAPI{podLog: strings.ReplaceAll(podLog, "REPO", repo)}
	apiSrv := httptest.NewServer(api.handler())
	t.Cleanup(apiSrv.Close)
	clock := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC) // a Sunday
	p := NewPrebuilds("")
	p.registry = &registryClient{HTTP: regSrv.Client(), auths: map[string]string{host: "agentloop:pw"}}
	p.now = func() time.Time { return clock }
	newDispatcher := func() *JobDispatcher {
		return &JobDispatcher{
			Client: newTestClient(t, apiSrv.URL), Namespace: "agentloop", LoopName: "acme",
			Template: workspaceTestTemplate(), AgentloopBinary: "/agentloop-bin/agentloop",
			Devcontainer: true, EnvbuilderCacheRepo: repo, Prebuilds: p,
		}
	}
	return reg, api, p, &clock, newDispatcher, repo
}

// TestPrebuildTransientCollectError: a failed log read after a successful
// build keeps the Job and retries; it is no build failure.
func TestPrebuildTransientCollectError(t *testing.T) {
	_, api, p, clock, newDispatcher, repo := prebuildFixture(t, cachedImagePrefix+"REPO@"+testDigest+"\n")
	ctx := context.Background()
	ref := agent.DevcontainerRef{Key: "k"}
	newDispatcher().UseDevcontainer(ctx, ref)
	api.setOutcome("Complete")
	api.logErr = http.StatusInternalServerError
	*clock = clock.Add(prebuildRecheck)
	d := newDispatcher()
	d.UseDevcontainer(ctx, ref)
	if d.prebuiltImage != "" || api.deleted != 0 || len(p.failures) != 0 {
		t.Fatalf("transient error: image %q deleted %d failures %v; want the Job kept, no failure", d.prebuiltImage, api.deleted, p.failures)
	}
	api.logErr = 0
	*clock = clock.Add(prebuildRecheck)
	d = newDispatcher()
	d.UseDevcontainer(ctx, ref)
	if d.prebuiltImage != repo+"@"+testDigest {
		t.Fatalf("retry after the transient error: image %q", d.prebuiltImage)
	}
}

// TestPrebuildWeekRollover: in a new week the loop keeps last week's image
// while the new one builds, then switches.
func TestPrebuildWeekRollover(t *testing.T) {
	_, api, _, clock, newDispatcher, repo := prebuildFixture(t, cachedImagePrefix+"REPO@"+testDigest+"\n")
	ctx := context.Background()
	ref := agent.DevcontainerRef{Key: "k"}
	newDispatcher().UseDevcontainer(ctx, ref)
	api.setOutcome("Complete")
	*clock = clock.Add(prebuildRecheck)
	d := newDispatcher()
	d.UseDevcontainer(ctx, ref)
	want := repo + "@" + testDigest
	if d.prebuiltImage != want {
		t.Fatalf("week 1: image %q", d.prebuiltImage)
	}
	*clock = clock.Add(24 * time.Hour) // Monday: a new ISO week
	d = newDispatcher()
	d.UseDevcontainer(ctx, ref)
	if d.prebuiltImage != want || api.created != 2 {
		t.Fatalf("new week: image %q created %d; want last week's image and a new prebuild", d.prebuiltImage, api.created)
	}
	// A changed devcontainer does not inherit the old image.
	d = newDispatcher()
	d.UseDevcontainer(ctx, agent.DevcontainerRef{Key: "changed"})
	if d.prebuiltImage != "" {
		t.Fatalf("changed devcontainer got the old image %q", d.prebuiltImage)
	}
}

// TestPrebuildOnePerLoop: while another key's prebuild of the loop runs, no
// second one starts; a finished one of another key is deleted.
func TestPrebuildOnePerLoop(t *testing.T) {
	_, api, _, clock, newDispatcher, _ := prebuildFixture(t, "")
	ctx := context.Background()
	running := Job{Metadata: ObjectMeta{Name: "agentloop-prebuild-old-acme", Labels: map[string]string{prebuildKeyLabel: "old", prebuildLoopLabel: "acme"}}}
	api.others = []Job{running}
	newDispatcher().UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.created != 0 {
		t.Fatalf("started a second prebuild while another runs (created=%d)", api.created)
	}
	api.mu.Lock()
	api.others[0].Status.Conditions = []JobCondition{{Type: "Complete", Status: "True"}}
	api.mu.Unlock()
	*clock = clock.Add(prebuildRecheck)
	newDispatcher().UseDevcontainer(ctx, agent.DevcontainerRef{Key: "k"})
	if api.created != 1 || len(api.others) != 0 {
		t.Fatalf("after the other finished: created %d, others %d; want one new and the old deleted", api.created, len(api.others))
	}
}

// TestPrebuildWithoutCloneHasNoSSHDInit: without a RunStore clone envbuilder
// clones by itself; there is no checkout to add the sshd feature to, and the
// prebuild still builds (without sshd).
func TestPrebuildWithoutCloneHasNoSSHDInit(t *testing.T) {
	d := &JobDispatcher{
		Namespace: "agentloop", LoopName: "acme", Template: workspaceTestTemplate(),
		AgentloopBinary: "/agentloop-bin/agentloop", DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1",
		Devcontainer: true, EnvbuilderCacheRepo: "registry.example:5000/agentloop-devcontainer",
	}
	job, err := d.buildPrebuildJob(context.Background(), "p", "k", agent.DevcontainerRef{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	inits, _ := job.Spec.Template.Spec["initContainers"].([]any)
	for _, raw := range inits {
		if raw.(map[string]any)["name"] == sshdInitContainer {
			t.Fatalf("%s without a clone to work on", sshdInitContainer)
		}
	}
}

// TestPrebuildSSHDInitSeesDevcontainerSettings: the sshd init container gets
// the build container's devcontainer location settings, from env and envFrom.
func TestPrebuildSSHDInitSeesDevcontainerSettings(t *testing.T) {
	tmpl := workspaceTestTemplate()
	c0 := tmpl["containers"].([]any)[0].(map[string]any)
	c0["env"] = append(c0["env"].([]any),
		map[string]any{"name": "ENVBUILDER_DEVCONTAINER_DIR", "value": "env"},
		map[string]any{"name": "ENVBUILDER_DOCKERFILE_PATH", "value": "Dockerfile"},
	)
	c0["envFrom"] = append(c0["envFrom"].([]any), map[string]any{"configMapRef": map[string]any{"name": "devcontainer-settings"}})
	d := &JobDispatcher{
		Namespace: "agentloop", LoopName: "acme", Template: tmpl,
		AgentloopBinary: "/agentloop-bin/agentloop", DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1",
		Devcontainer: true, EnvbuilderCacheRepo: "registry.example:5000/agentloop-devcontainer",
		EnvbuilderCacheSecret: "agentloop-zot-push", GRPC: workspaceTestGRPC,
	}
	job, err := d.buildPrebuildJob(context.Background(), "p", "k", agent.DevcontainerRef{Key: "k", Commit: "c"})
	if err != nil {
		t.Fatal(err)
	}
	sshd := containerByName(t, job.Spec.Template.Spec, "initContainers", sshdInitContainer)
	names := envNames(sshd)
	if names["ENVBUILDER_DEVCONTAINER_DIR"] != "env" || names["ENVBUILDER_DOCKERFILE_PATH"] != "Dockerfile" || len(names) != 2 {
		t.Errorf("%s env = %v", sshdInitContainer, names)
	}
	if js, _ := json.Marshal(sshd["envFrom"]); !strings.Contains(string(js), "devcontainer-settings") {
		t.Errorf("%s envFrom = %s, want the build container's ConfigMap", sshdInitContainer, js)
	}
}

// TestDevcontainerCacheRepoOptional: there is no default cache repo (#1012).
// An empty EnvbuilderCacheRepo builds without a layer cache: no cache env, no
// docker-config init container, no push credential. A set repo enables it.
func TestDevcontainerCacheRepoOptional(t *testing.T) {
	podJSON := func(repo string) string {
		t.Helper()
		d := &JobDispatcher{
			Namespace: "agentloop", LoopName: "acme", Template: workspaceTestTemplate(),
			AgentloopBinary: "/agentloop-bin/agentloop", DefaultImage: "ghcr.io/guettli/agentloop:v0.0.1",
			Devcontainer: true, EnvbuilderCacheRepo: repo, GRPC: workspaceTestGRPC,
		}
		in := d.podInput("", agent.Issue{Number: 1},
			agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s", CloneDir: "/c"})
		in.RunStoreTokenSecs = 3600
		spec, err := buildWorkerPodSpec(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cacheMarks := []string{"ENVBUILDER_CACHE_REPO", "ENVBUILDER_PUSH_IMAGE", "ENVBUILDER_EXIT_ON_PUSH_FAILURE", "DOCKER_CONFIG", "envbuilder-docker-config", ghcrPullSecretName}
	empty := podJSON("")
	for _, m := range cacheMarks {
		if strings.Contains(empty, m) {
			t.Errorf("no cache repo, but the Pod has %s: %s", m, empty)
		}
	}
	set := podJSON("registry.example:5000/agentloop-devcontainer")
	for _, m := range append(cacheMarks, "registry.example:5000/agentloop-devcontainer") {
		if !strings.Contains(set, m) {
			t.Errorf("cache repo set, but the Pod lacks %s: %s", m, set)
		}
	}
}

// TestPrebuildNeedsCacheRepo: prebuilt images are tagged in the cache repo,
// so a prebuild without one fails rather than guessing a repo (#1012).
func TestPrebuildNeedsCacheRepo(t *testing.T) {
	d := &JobDispatcher{LoopName: "acme", Devcontainer: true, Prebuilds: NewPrebuilds("")}
	_, err := d.Prebuilds.resolve(context.Background(), d, agent.DevcontainerRef{Key: "k", Commit: "c"})
	if err == nil || !strings.Contains(err.Error(), "EnvbuilderCacheRepo") {
		t.Fatalf("resolve without a cache repo: err = %v, want a missing-cache-repo error", err)
	}
}
