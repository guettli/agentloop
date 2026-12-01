package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
)

func TestSafeJobNameTruncates(t *testing.T) {
	name := SafeJobName("agentloop", "very-long-repo-name", "issue-12345", "run-20251201T120000Z")
	if len(name) > JobNameMaxLen {
		t.Fatalf("name %q exceeds %d bytes", name, JobNameMaxLen)
	}
	if !strings.HasPrefix(name, "agentloop-") {
		t.Errorf("name %q lost its prefix on truncation", name)
	}
	if strings.HasSuffix(name, "-") {
		t.Errorf("name %q ends with dash", name)
	}
}

func TestSafeJobNameLowercasesAndSanitises(t *testing.T) {
	name := SafeJobName("agentloop", "My Repo", "Issue!7", "Run/A")
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if !valid {
			t.Fatalf("name %q contains invalid rune %q", name, r)
		}
	}
}

func TestJobStatusDone(t *testing.T) {
	cases := []struct {
		name string
		s    JobStatus
		done bool
	}{
		{"empty", JobStatus{}, false},
		{"active", JobStatus{Active: 1}, false},
		{"complete", JobStatus{Conditions: []JobCondition{{Type: "Complete", Status: "True"}}}, true},
		{"failed", JobStatus{Conditions: []JobCondition{{Type: "Failed", Status: "True"}}}, true},
		{"complete-false", JobStatus{Conditions: []JobCondition{{Type: "Complete", Status: "False"}}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.s.Done(); got != c.done {
				t.Errorf("Done() = %v, want %v", got, c.done)
			}
		})
	}
}

func TestOverlayWorkerCommandSetsArgsAndEnv(t *testing.T) {
	template := PodSpec{
		"restartPolicy": "Never",
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/example/agentloop:dev",
				"env":   []any{map[string]any{"name": "FOO", "value": "bar"}},
			},
		},
	}
	issue := agent.Issue{Number: 42, Title: "boom", URL: "https://x/issues/42"}
	spec := agent.StartSpec{
		Session:    "agentloop-acme-issue-42",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: "/data/agentloop/acme/issues/42.meta/run-1/prompt.md",
		OutputPath: "/data/agentloop/acme/issues/42.meta/run-1/output.json",
		StderrPath: "/data/agentloop/acme/issues/42.meta/run-1/stderr",
	}
	out := overlayWorkerCommand(template, "/usr/local/bin/agentloop", "", "", "/data/agentloop/acme/issues/42.meta/run-1/acpx-config", issue, spec, nil)
	containers, _ := out["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(containers))
	}
	c0, _ := containers[0].(map[string]any)
	if c0["image"] != "ghcr.io/example/agentloop:dev" {
		t.Errorf("empty workerImage should keep template image, got %v", c0["image"])
	}
	cmd, _ := c0["command"].([]string)
	if len(cmd) != 1 || cmd[0] != "/usr/local/bin/agentloop" {
		t.Fatalf("command = %v, want [/usr/local/bin/agentloop]", cmd)
	}
	args, _ := c0["args"].([]string)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run-issue", "--issue 42", "--session agentloop-acme-issue-42",
		"--prompt " + spec.PromptPath,
		"--acpx-config /data/agentloop/acme/issues/42.meta/run-1/acpx-config",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in %q", want, joined)
		}
	}
	envs, _ := c0["env"].([]any)
	if len(envs) < 4 {
		t.Fatalf("env should include the original entry plus the 3 issue vars, got %d entries", len(envs))
	}
	// Check the operator's original env is preserved.
	first, _ := envs[0].(map[string]any)
	if first["name"] != "FOO" || first["value"] != "bar" {
		t.Errorf("first env should be the operator-supplied FOO=bar, got %v", first)
	}
}

func TestOverlayWorkerCommandOverridesImage(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{"name": "worker", "image": "ghcr.io/guettli/default:latest"},
		},
	}
	out := overlayWorkerCommand(template, "/bin/agentloop", "ghcr.io/acme/repo-dev:latest", "", "",
		agent.Issue{Number: 7}, agent.StartSpec{
			Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
		}, nil)
	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	if c0["image"] != "ghcr.io/acme/repo-dev:latest" {
		t.Errorf("workerImage override not applied, got %v", c0["image"])
	}
	// The source template must not be mutated by the override.
	srcContainers, _ := template["containers"].([]any)
	src, _ := srcContainers[0].(map[string]any)
	if src["image"] != "ghcr.io/guettli/default:latest" {
		t.Errorf("template image was mutated: %v", src["image"])
	}
}

func TestOverlayDevcontainerWorker(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "ghcr.io/guettli/sharedinbox-dev:latest",
				"env": []any{
					map[string]any{"name": "HOME", "value": "/home/agentloop"},
					map[string]any{"name": "XDG_CACHE_HOME", "value": "/data"},
				},
			},
		},
	}
	issue := agent.Issue{Number: 42, Title: "boom", URL: "https://x/issues/42"}
	spec := agent.StartSpec{
		Session:    "agentloop-acme-issue-42",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: "/data/agentloop/acme/issues/42.meta/run-1/prompt.md",
		OutputPath: "/data/agentloop/acme/issues/42.meta/run-1/output.json",
		StderrPath: "/data/agentloop/acme/issues/42.meta/run-1/stderr",
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/agentloop-bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "ghcr.io/guettli/sharedinbox-dev:latest", "", "",
		"/data/agentloop/acme/issues/42.meta/run-1/acpx-config", issue, spec, nil)
	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)

	if c0["image"] != "ghcr.io/coder/envbuilder:1.3.0" {
		t.Errorf("image = %v, want envbuilder", c0["image"])
	}
	// envbuilder is the entrypoint: command/args must be cleared.
	if _, ok := c0["command"]; ok {
		t.Errorf("command should be unset in devcontainer mode, got %v", c0["command"])
	}
	if _, ok := c0["args"]; ok {
		t.Errorf("args should be unset in devcontainer mode, got %v", c0["args"])
	}
	// Build needs root.
	sc, _ := c0["securityContext"].(map[string]any)
	if sc["runAsUser"] != int64(0) {
		t.Errorf("worker should run as root for the build, got %v", sc["runAsUser"])
	}

	env := map[string]string{}
	for _, e := range c0["env"].([]any) {
		m := e.(map[string]any)
		env[m["name"].(string)] = m["value"].(string)
	}
	if env["ENVBUILDER_WORKSPACE_FOLDER"] != spec.CloneDir {
		t.Errorf("ENVBUILDER_WORKSPACE_FOLDER = %q, want %q", env["ENVBUILDER_WORKSPACE_FOLDER"], spec.CloneDir)
	}
	if env["ENVBUILDER_INIT_COMMAND"] != "/bin/sh" {
		t.Errorf("ENVBUILDER_INIT_COMMAND = %q", env["ENVBUILDER_INIT_COMMAND"])
	}
	if env["ENVBUILDER_FALLBACK_IMAGE"] != "ghcr.io/guettli/sharedinbox-dev:latest" {
		t.Errorf("ENVBUILDER_FALLBACK_IMAGE = %q", env["ENVBUILDER_FALLBACK_IMAGE"])
	}
	// HOME must be restored (envbuilder overrides it) and the worker exec'd.
	script := env["ENVBUILDER_INIT_SCRIPT"]
	for _, want := range []string{
		"export HOME='/home/agentloop';",
		"exec '/agentloop-bin/agentloop' 'run-issue' '--issue' '42'",
		"'--session' 'agentloop-acme-issue-42'",
		"'--clone-dir' '/data/agentloop/acme/issues/42'",
		"'--acpx-config' '/data/agentloop/acme/issues/42.meta/run-1/acpx-config'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("init script missing %q in:\n%s", want, script)
		}
	}
	// Operator env (XDG) must be preserved.
	if env["XDG_CACHE_HOME"] != "/data" {
		t.Errorf("XDG_CACHE_HOME should be preserved, got %q", env["XDG_CACHE_HOME"])
	}
	// The per-issue env vars are still added.
	if env["AGENTLOOP_ISSUE_NUMBER"] != "42" {
		t.Errorf("AGENTLOOP_ISSUE_NUMBER = %q", env["AGENTLOOP_ISSUE_NUMBER"])
	}
}

func TestOverlayDevcontainerWorkerNoFallbackImage(t *testing.T) {
	template := PodSpec{
		"containers": []any{map[string]any{"name": "worker"}},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 1}, agent.StartSpec{
			Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
		}, nil)
	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	for _, e := range c0["env"].([]any) {
		m := e.(map[string]any)
		if m["name"] == "ENVBUILDER_FALLBACK_IMAGE" {
			t.Errorf("no fallback image set, ENVBUILDER_FALLBACK_IMAGE should be absent")
		}
	}
	// No HOME in template → init script must not export an empty HOME.
	var script string
	for _, e := range c0["env"].([]any) {
		m := e.(map[string]any)
		if m["name"] == "ENVBUILDER_INIT_SCRIPT" {
			script = m["value"].(string)
		}
	}
	if strings.Contains(script, "export HOME") {
		t.Errorf("init script should not export HOME when template has none: %s", script)
	}
}

func TestOverlayDevcontainerWorkerLayerCache(t *testing.T) {
	// When a cache repo is configured, envbuilder must push/pull built layers so
	// warm runs skip the full rebuild (issue #1189): CACHE_REPO + PUSH_IMAGE set,
	// auth wired via DOCKER_CONFIG + an init container that materialises the
	// ghcr-pull dockerconfig on the writable /data volume (not a Secret mount that
	// envbuilder's temp-remount would break on, #1187).
	template := PodSpec{
		"containers": []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"}},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "registry.example/acme/devcontainer-cache", "",
		agent.Issue{Number: 1}, agent.StartSpec{
			Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
		}, nil)
	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	env := map[string]string{}
	for _, e := range c0["env"].([]any) {
		m := e.(map[string]any)
		if v, ok := m["value"].(string); ok {
			env[m["name"].(string)] = v
		}
	}
	if env["ENVBUILDER_CACHE_REPO"] != "registry.example/acme/devcontainer-cache" {
		t.Errorf("ENVBUILDER_CACHE_REPO = %q, want the cache repo", env["ENVBUILDER_CACHE_REPO"])
	}
	if env["ENVBUILDER_PUSH_IMAGE"] != "true" {
		t.Errorf("ENVBUILDER_PUSH_IMAGE = %q, want true", env["ENVBUILDER_PUSH_IMAGE"])
	}
	// A cache-push failure must abort the run, not degrade to a warning that
	// silently disables the cache (issue #1360).
	if env["ENVBUILDER_EXIT_ON_PUSH_FAILURE"] != "true" {
		t.Errorf("ENVBUILDER_EXIT_ON_PUSH_FAILURE = %q, want true", env["ENVBUILDER_EXIT_ON_PUSH_FAILURE"])
	}
	if env["DOCKER_CONFIG"] != "/data/.docker" {
		t.Errorf("DOCKER_CONFIG = %q, want /data/.docker", env["DOCKER_CONFIG"])
	}
	// The credential must never be an ENVBUILDER_DOCKER_CONFIG_BASE64 secretKeyRef:
	// envbuilder base64-decodes that, but a Secret key surfaces raw JSON, which
	// would hard-fail the build ("decode docker config").
	for _, e := range c0["env"].([]any) {
		if e.(map[string]any)["name"] == "ENVBUILDER_DOCKER_CONFIG_BASE64" {
			t.Error("ENVBUILDER_DOCKER_CONFIG_BASE64 must not be set (envbuilder base64-decodes it)")
		}
	}
	// The init container feeds the ghcr-pull dockerconfig via a secretKeyRef env.
	ics, _ := out["initContainers"].([]any)
	var dc map[string]any
	for _, icRaw := range ics {
		if ic := icRaw.(map[string]any); ic["name"] == "envbuilder-docker-config" {
			dc = ic
		}
	}
	if dc == nil {
		t.Fatalf("envbuilder-docker-config init container missing: %v", ics)
	}
	ref := dc["env"].([]any)[0].(map[string]any)
	skr := ref["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
	if skr["name"] != "ghcr-pull" || skr["key"] != ".dockerconfigjson" {
		t.Errorf("docker-config secretKeyRef = %v, want ghcr-pull/.dockerconfigjson", skr)
	}
}

func TestOverlayDevcontainerWorkerNoLayerCache(t *testing.T) {
	// Empty cache repo → no cache env and no docker-config init container.
	template := PodSpec{
		"containers": []any{map[string]any{"name": "worker", "image": "img"}},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 1}, agent.StartSpec{
			Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
		}, nil)
	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	for _, e := range c0["env"].([]any) {
		switch e.(map[string]any)["name"] {
		case "ENVBUILDER_CACHE_REPO", "ENVBUILDER_PUSH_IMAGE", "ENVBUILDER_EXIT_ON_PUSH_FAILURE", "DOCKER_CONFIG":
			t.Errorf("%v should be absent without a cache repo", e.(map[string]any)["name"])
		}
	}
	ics, _ := out["initContainers"].([]any)
	for _, icRaw := range ics {
		if icRaw.(map[string]any)["name"] == "envbuilder-docker-config" {
			t.Error("envbuilder-docker-config init container should be absent without a cache repo")
		}
	}
}

func TestOverlayDevcontainerWorkerClonesRepoInInitContainer(t *testing.T) {
	template := PodSpec{
		"containers": []any{map[string]any{"name": "worker", "image": "ghcr.io/guettli/agentloop:latest"}},
	}
	grpc := &GRPCWorkerConfig{
		Endpoint:         "leader:9090",
		RepoURL:          "https://github.com/guettli/sharedinbox",
		HeadBranch:       "main",
		CredentialHelper: "!'/agentloop-bin/agentloop' git-credential",
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 702}, agent.StartSpec{
			Session: "s", CloneDir: "/data/agentloop/sharedinbox/issues/702", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
		}, grpc)
	ics, _ := out["initContainers"].([]any)
	foundClone := false
	for _, icRaw := range ics {
		ic := icRaw.(map[string]any)
		if ic["name"] == "clone-repo" {
			foundClone = true
			if ic["image"] != "ghcr.io/guettli/agentloop:latest" {
				t.Errorf("clone-repo image = %v, want ghcr.io/guettli/agentloop:latest", ic["image"])
			}
			cmd := ic["command"].([]string)
			if len(cmd) < 3 || !strings.Contains(cmd[2], "git -c credential.helper=") {
				t.Errorf("clone-repo command = %v, want git clone with credential helper", cmd)
			}
		}
	}
	if !foundClone {
		t.Errorf("clone-repo init container should be added in grpc mode")
	}
}

func TestEnsurePrepDataDirs(t *testing.T) {
	template := PodSpec{
		"initContainers": []any{
			map[string]any{
				"name":    "prep-data",
				"command": []string{"sh", "-c", "mkdir -p /data/home /data/cache /data/bin"},
			},
		},
		"containers": []any{map[string]any{"name": "worker"}},
	}
	spec := agent.StartSpec{
		CloneDir:   "/data/agentloop/sharedinbox/issues/702",
		PromptPath: "/data/agentloop/sharedinbox/issues/702.meta/run-1/prompt.md",
		OutputPath: "/data/agentloop/sharedinbox/issues/702.meta/run-1/output.json",
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop", "ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 702}, spec, nil)
	ics, _ := out["initContainers"].([]any)
	ic0, _ := ics[0].(map[string]any)
	cmd, _ := ic0["command"].([]string)
	if len(cmd) < 3 || !strings.Contains(cmd[2], "/data/agentloop/sharedinbox/issues") {
		t.Errorf("prep-data command = %v, want it to pre-create workspace and meta dirs", cmd)
	}
}

func TestOverlayWorkerCommandPreservesImagePullSecrets(t *testing.T) {
	// imagePullSecrets is the operator's way to make a private worker image
	// pullable (issue #219). The dispatcher must not strip the field during
	// its command/env overlay.
	template := PodSpec{
		"serviceAccountName": "agentloop",
		"imagePullSecrets":   []any{map[string]any{"name": "ghcr-pull"}},
		"containers": []any{
			map[string]any{"name": "worker", "image": "ghcr.io/guettli/sharedinbox-dev:latest"},
		},
	}
	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", "", agent.Issue{Number: 1}, agent.StartSpec{
		Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
	}, nil)
	refs, ok := out["imagePullSecrets"].([]any)
	if !ok || len(refs) != 1 {
		t.Fatalf("imagePullSecrets dropped by overlay: %v", out["imagePullSecrets"])
	}
	first, _ := refs[0].(map[string]any)
	if first["name"] != "ghcr-pull" {
		t.Errorf("imagePullSecrets entry mangled: %v", first)
	}
}

func TestOverlayWorkerCommandDeepCopies(t *testing.T) {
	template := PodSpec{
		"containers": []any{map[string]any{"name": "a"}},
	}
	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", "", agent.Issue{Number: 1}, agent.StartSpec{
		Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
	}, nil)
	// Mutating the output should not touch the source template.
	outContainers, _ := out["containers"].([]any)
	if c0, ok := outContainers[0].(map[string]any); ok {
		c0["name"] = "mutated"
	}
	srcContainers, _ := template["containers"].([]any)
	src, _ := srcContainers[0].(map[string]any)
	if src["name"] != "a" {
		t.Fatalf("template was mutated: %v", src)
	}
}

func TestJobDispatcherStartCreatesJob(t *testing.T) {
	var lastJob Job
	var createCount int
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		createCount++
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastJob = j
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	logBuf := &bytes.Buffer{}
	prevLog := log.Writer()
	log.SetOutput(logBuf)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	client := newTestClient(t, ts.URL)
	d := &JobDispatcher{
		Client:          client,
		Namespace:       "agentloop",
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		},
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
	}
	runDir := t.TempDir()
	spec := agent.StartSpec{
		Config:     &agent.Config{Agent: "claude", Timeout: 1800},
		Session:    "agentloop-acme-issue-42",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: filepath.Join(runDir, "prompt.md"),
		OutputPath: filepath.Join(runDir, "output.json"),
		StderrPath: filepath.Join(runDir, "stderr"),
	}
	info, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if createCount != 1 {
		t.Fatalf("expected 1 CreateJob call, got %d", createCount)
	}
	// Start must stage the acpx-config next to the prompt for the worker.
	staged := filepath.Join(runDir, "acpx-config")
	if data, err := os.ReadFile(staged); err != nil {
		t.Errorf("acpx-config not staged for worker: %v", err)
	} else if !strings.Contains(string(data), "agent: claude") {
		t.Errorf("staged acpx-config missing agent field: %s", data)
	}
	if info.Match == "" {
		t.Fatal("Start returned an info with empty Match")
	}
	if !strings.Contains(lastJob.Metadata.Name, "issue-42") {
		t.Errorf("job name should encode the issue number, got %q", lastJob.Metadata.Name)
	}
	if lastJob.Spec.ActiveDeadlineSeconds == nil || *lastJob.Spec.ActiveDeadlineSeconds < 1800 {
		t.Errorf("ActiveDeadlineSeconds should be >= 1800 (acpx timeout), got %v", lastJob.Spec.ActiveDeadlineSeconds)
	}
	labels := lastJob.Spec.Template.Metadata.Labels
	if labels["agentloop.io/issue"] != "42" || labels["agentloop.io/loop"] != "acme" {
		t.Errorf("template labels missing or wrong: %v", labels)
	}
	// An unset StartSpec.Kind must default to the label-state-machine lane
	// so pre-#852 callers keep dispatching label-lane runs (issue #852).
	if labels[kindLabel] != agent.KindIssue {
		t.Errorf("template kind label = %q, want %q", labels[kindLabel], agent.KindIssue)
	}
	// Adopt's labelSelector List matches on the Job's own labels, not the Pod
	// template's, so a leader rollover can only re-attach to live workers
	// when both label sets are populated (issue #222).
	jobLabels := lastJob.Metadata.Labels
	if jobLabels["agentloop.io/issue"] != "42" || jobLabels["agentloop.io/loop"] != "acme" {
		t.Errorf("Job metadata labels missing or wrong: %v", jobLabels)
	}
	if jobLabels[kindLabel] != agent.KindIssue {
		t.Errorf("Job kind label = %q, want %q", jobLabels[kindLabel], agent.KindIssue)
	}
	// The dispatcher must log the worker Job name so an operator reading the
	// leader log can run `kubectl logs job/<name>` without guessing.
	logged := logBuf.String()
	for _, want := range []string{
		"dispatched worker",
		"job=" + lastJob.Metadata.Name,
		"loop=acme",
		"issue=42",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("dispatch log missing %q in %q", want, logged)
		}
	}
}

// TestJobDispatcherStartInjectsSecretVolume asserts the dispatcher actually
// wires injectSecretVolume into the Start path: a bare (non-devcontainer)
// worker Pod built through Start must carry the three /run/agentloop/secrets/*
// mounts. injectSecretVolume is unit-tested in isolation (secrets_test.go); this
// guards that Start keeps calling it.
func TestJobDispatcherStartInjectsSecretVolume(t *testing.T) {
	var lastJob Job
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastJob = j
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:          newTestClient(t, ts.URL),
		Namespace:       "agentloop",
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		},
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
	}
	runDir := t.TempDir()
	spec := agent.StartSpec{
		Config:     &agent.Config{Agent: "claude", Timeout: 1800},
		Session:    "agentloop-acme-issue-42",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: filepath.Join(runDir, "prompt.md"),
		OutputPath: filepath.Join(runDir, "output.json"),
		StderrPath: filepath.Join(runDir, "stderr"),
	}
	if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec); err != nil {
		t.Fatalf("Start: %v", err)
	}

	got := secretVolumeMounts(t, lastJob.Spec.Template.Spec)
	want := []secVol{
		{"/run/agentloop/secrets/instance", "agentloop-worker-files", true, true},
		{"/run/agentloop/secrets/repo", "agentloop-repo-acme-files", true, true},
		{"/run/agentloop/secrets/issue", "agentloop-repo-acme-issue-42-files", true, true},
	}
	if len(got) != len(want) {
		t.Fatalf("secret volume mounts = %v, want %d (instance→repo→issue)", got, len(want))
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("mount[%d] = %+v, want %+v", i, got[i], w)
		}
	}
}

// TestJobDispatcherStartDevcontainerSkipsSecretVolume asserts the #1188 carve-out
// holds through the Start path: a devcontainer worker gets NO secret volume mounts
// (envbuilder crash-loops on read-only Secret mounts) but still receives the same
// Secrets as env vars (envFrom), so only the volume — not all secrets — is skipped.
func TestJobDispatcherStartDevcontainerSkipsSecretVolume(t *testing.T) {
	var lastJob Job
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastJob = j
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:          newTestClient(t, ts.URL),
		Namespace:       "agentloop",
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		},
		Devcontainer:    true,
		WorkerImage:     "ghcr.io/guettli/sharedinbox-dev:latest",
		EnvbuilderImage: "ghcr.io/coder/envbuilder:1.3.0",
		PollInterval:    time.Second,
		liveCache:       newLiveCache(),
	}
	runDir := t.TempDir()
	spec := agent.StartSpec{
		Config:     &agent.Config{Agent: "claude", Timeout: 1800},
		Session:    "agentloop-acme-issue-42",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: filepath.Join(runDir, "prompt.md"),
		OutputPath: filepath.Join(runDir, "output.json"),
		StderrPath: filepath.Join(runDir, "stderr"),
	}
	if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := secretVolumeMounts(t, lastJob.Spec.Template.Spec); len(got) != 0 {
		t.Errorf("devcontainer worker must get no secret volume mounts, got %v", got)
	}
	// The Secrets must still reach the worker as env vars.
	got := envFromNames(t, lastJob.Spec.Template.Spec)
	want := []string{
		"agentloop-worker-env",
		"agentloop-repo-acme-env",
		"agentloop-repo-acme-issue-42-env",
	}
	if len(got) != len(want) {
		t.Fatalf("envFrom = %v, want %d entries (instance→repo→issue)", got, len(want))
	}
	for i, w := range want {
		if got[i].name != w {
			t.Errorf("envFrom[%d].name = %q, want %q", i, got[i].name, w)
		}
	}
}

// TestJobDispatcherStartUsesSpecTimeoutSecs: when a per-prompt budget is set
// (StartSpec.TimeoutSecs), the Job's activeDeadlineSeconds must match it
// rather than the loop-wide acpx-config default. Otherwise raising a single
// prompt's Timeout has no effect on the worker Pod and the long task is
// still killed at 30 min (issue #298).
func TestJobDispatcherStartUsesSpecTimeoutSecs(t *testing.T) {
	var lastJob Job
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastJob = j
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:          newTestClient(t, ts.URL),
		Namespace:       "agentloop",
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		},
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
	}
	runDir := t.TempDir()
	spec := agent.StartSpec{
		Config:      &agent.Config{Agent: "claude", Timeout: 1800},
		Session:     "agentloop-acme-issue-42",
		CloneDir:    "/data/agentloop/acme/issues/42",
		PromptPath:  filepath.Join(runDir, "prompt.md"),
		OutputPath:  filepath.Join(runDir, "output.json"),
		StderrPath:  filepath.Join(runDir, "stderr"),
		TimeoutSecs: 5400, // 90 min — bigger than Config.Timeout
	}
	if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if lastJob.Spec.ActiveDeadlineSeconds == nil {
		t.Fatal("ActiveDeadlineSeconds was not set")
	}
	// Spec budget (5400) + the 60s dispatcher margin is the lower bound.
	if got := *lastJob.Spec.ActiveDeadlineSeconds; got < 5400 || got < int64(spec.TimeoutSecs)+60 {
		t.Errorf("ActiveDeadlineSeconds = %d, want >= %d (spec.TimeoutSecs+60)", got, spec.TimeoutSecs+60)
	}
}

// TestJobDispatcherGRPCSetsGraceAndAdditiveDeadline proves a PV-free (grpc)
// worker Job gets terminationGracePeriodSeconds so Kubernetes does not SIGKILL
// mid-snapshot, and that activeDeadlineSeconds is made additive with that grace
// so the hard wall lands strictly after the wind-down window (issue #1200).
func TestJobDispatcherGRPCSetsGraceAndAdditiveDeadline(t *testing.T) {
	var lastJob Job
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastJob = j
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:          newTestClient(t, ts.URL),
		Namespace:       "agentloop",
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		},
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
		GRPC: &GRPCWorkerConfig{
			RepoURL:          "https://forge/acme.git",
			HeadBranch:       "main",
			CredentialHelper: "!/bin/true",
			Endpoint:         "runstore:9090",
		},
	}
	runDir := filepath.Join(t.TempDir(), "acme", "issues", "42.meta", "run-20260101T000000Z")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spec := agent.StartSpec{
		Config:     &agent.Config{Agent: "claude", Timeout: 1800},
		Session:    "agentloop-acme-issue-42-code",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: filepath.Join(runDir, "prompt.md"),
		OutputPath: filepath.Join(runDir, "output.json"),
		StderrPath: filepath.Join(runDir, "stderr"),
	}
	if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// The Pod is bound to its repo, which GetForgeToken checks (#1623).
	if got := lastJob.Spec.Template.Metadata.Annotations[workerRepoAnnotation]; got != "https://forge/acme.git" {
		t.Errorf("repo annotation = %q", got)
	}
	grace, ok := lastJob.Spec.Template.Spec["terminationGracePeriodSeconds"]
	if !ok {
		t.Fatal("terminationGracePeriodSeconds was not set on a grpc worker Pod")
	}
	// The Job round-trips through JSON, so the numeric value decodes as float64.
	graceF, ok := grace.(float64)
	if !ok || int64(graceF) != workerTerminationGraceSecs {
		t.Errorf("terminationGracePeriodSeconds = %v (%T), want %d", grace, grace, workerTerminationGraceSecs)
	}
	if lastJob.Spec.ActiveDeadlineSeconds == nil {
		t.Fatal("ActiveDeadlineSeconds was not set")
	}
	// budget(1800) + the leader's watchdog allowance (startup margin + the
	// wind-down grace, since this is a grpc worker) + the hard-kill lead, all
	// additive — so the wind-down, the watchdog and the Kubernetes kill land in
	// that order (issue #1327). Derived from WatchdogGrace rather than spelled
	// out, so the deadline cannot drift away from the watchdog's threshold.
	wantGrace := d.grace() + time.Duration(imagePullMarginSecs+workerTerminationGraceSecs)*time.Second
	if got := d.WatchdogGrace(); got != wantGrace {
		t.Errorf("WatchdogGrace = %s, want %s", got, wantGrace)
	}
	want := int64(1800) + int64(wantGrace/time.Second) + watchdogHardKillLeadSecs
	if got := *lastJob.Spec.ActiveDeadlineSeconds; got != want {
		t.Errorf("ActiveDeadlineSeconds = %d, want %d (budget+watchdogGrace+lead)", got, want)
	}
}

func TestJobDispatcherLiveCachesAndExpires(t *testing.T) {
	var getCount int
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		getCount++
		// Active job (still running): no conditions, no Failed > 0.
		_ = json.NewEncoder(w).Encode(Job{
			Metadata: ObjectMeta{Name: "x"},
			Status:   JobStatus{Active: 1},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	now := time.Unix(0, 0)
	d := &JobDispatcher{
		Client:       newTestClient(t, ts.URL),
		Namespace:    "agentloop",
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
		Now:          func() time.Time { return now },
	}
	info := lock.Info{Match: "running-job"}
	if !d.Live(info) {
		t.Fatal("active job should be Live")
	}
	if !d.Live(info) {
		t.Fatal("active job should remain Live on the second call (cached)")
	}
	if getCount != 1 {
		t.Errorf("expected exactly 1 API call (second served from cache); got %d", getCount)
	}
	now = now.Add(2 * time.Second) // expire the cache entry
	if !d.Live(info) {
		t.Fatal("active job should still be Live after cache expiry")
	}
	if getCount != 2 {
		t.Errorf("after cache expiry, expected 2 total API calls; got %d", getCount)
	}
}

func TestJobDispatcherLiveTreatsNotFoundAsDead(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, "NotFound", "missing")
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:       newTestClient(t, ts.URL),
		Namespace:    "agentloop",
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
	}
	if d.Live(lock.Info{Match: "missing-job"}) {
		t.Fatal("a NotFound job must be reported as not Live")
	}
}

func TestClientListJobsSendsLabelSelector(t *testing.T) {
	var gotPath string
	var items = []Job{{Metadata: ObjectMeta{Name: "a"}}, {Metadata: ObjectMeta{Name: "b"}}}
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_ = json.NewEncoder(w).Encode(JobList{Items: items})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	client := newTestClient(t, ts.URL)
	jobs, err := client.ListJobs(context.Background(), "agentloop", "agentloop.io/loop=acme")
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 2 || jobs[0].Metadata.Name != "a" {
		t.Fatalf("decoded jobs = %+v, want 2 items starting with a", jobs)
	}
	// The selector must be URL-encoded so an "=" inside it does not break the
	// API server's query parser.
	if !strings.Contains(gotPath, "labelSelector=agentloop.io%2Floop%3Dacme") {
		t.Errorf("path %q does not carry the URL-encoded labelSelector", gotPath)
	}
}

func TestJobDispatcherAdoptReturnsLiveOnly(t *testing.T) {
	// Three workers: one is live (Active=1), one finished cleanly (Complete),
	// one failed. Adopt must return only the live one and parse its issue
	// number from the agentloop.io/issue label.
	items := []Job{
		{
			Metadata: ObjectMeta{Name: "live", Labels: map[string]string{"agentloop.io/issue": "42"}},
			Status:   JobStatus{Active: 1},
		},
		{
			Metadata: ObjectMeta{Name: "done", Labels: map[string]string{"agentloop.io/issue": "11"}},
			Status:   JobStatus{Conditions: []JobCondition{{Type: "Complete", Status: "True"}}},
		},
		{
			Metadata: ObjectMeta{Name: "failed", Labels: map[string]string{"agentloop.io/issue": "12"}},
			Status:   JobStatus{Failed: 1, Conditions: []JobCondition{{Type: "Failed", Status: "True"}}},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(JobList{Items: items})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:    newTestClient(t, ts.URL),
		Namespace: "agentloop",
		LoopName:  "acme",
	}
	got, err := d.Adopt(context.Background())
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Adopt returned %d entries, want 1: %+v", len(got), got)
	}
	info, ok := got[42]
	if !ok {
		t.Fatalf("Adopt missing the live worker; got %+v", got)
	}
	if info.Match != "live" {
		t.Errorf("adopted Match = %q, want %q", info.Match, "live")
	}
}

func TestJobDispatcherAdoptSkipsUnparseableIssueLabel(t *testing.T) {
	// Labels can be missing, empty, non-numeric or zero — none of those map
	// back to an issue, so Adopt must skip them rather than mis-attribute a
	// running worker.
	items := []Job{
		{Metadata: ObjectMeta{Name: "no-label"}, Status: JobStatus{Active: 1}},
		{Metadata: ObjectMeta{Name: "empty", Labels: map[string]string{"agentloop.io/issue": ""}}, Status: JobStatus{Active: 1}},
		{Metadata: ObjectMeta{Name: "non-numeric", Labels: map[string]string{"agentloop.io/issue": "not-a-number"}}, Status: JobStatus{Active: 1}},
		{Metadata: ObjectMeta{Name: "zero", Labels: map[string]string{"agentloop.io/issue": "0"}}, Status: JobStatus{Active: 1}},
		{Metadata: ObjectMeta{Name: "good", Labels: map[string]string{"agentloop.io/issue": "7"}}, Status: JobStatus{Active: 1}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(JobList{Items: items})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:    newTestClient(t, ts.URL),
		Namespace: "agentloop",
		LoopName:  "acme",
	}
	got, err := d.Adopt(context.Background())
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if len(got) != 1 || got[7].Match != "good" {
		t.Fatalf("Adopt should keep only the well-labelled live worker; got %+v", got)
	}
}

// TestJobDispatcherAdoptIgnoresAnswerLane: the mention-answer lane creates
// worker Jobs with identical loop+issue labels but is tracked by its own
// answer.lock; Adopt must skip those so their names never overwrite the
// issue's agent.lock (issue #852). A Job with no kind label is still
// adopted for rollout compatibility with Jobs that predate the label.
func TestJobDispatcherAdoptIgnoresAnswerLane(t *testing.T) {
	items := []Job{
		{
			Metadata: ObjectMeta{Name: "issue-lane", Labels: map[string]string{
				"agentloop.io/issue": "42",
				kindLabel:            agent.KindIssue,
			}},
			Status: JobStatus{Active: 1},
		},
		{
			Metadata: ObjectMeta{Name: "answer-lane", Labels: map[string]string{
				"agentloop.io/issue": "42",
				kindLabel:            agent.KindAnswer,
			}},
			Status: JobStatus{Active: 1},
		},
		{
			// Pre-#852 Job in flight during a rollout: no kind label.
			Metadata: ObjectMeta{Name: "pre-852", Labels: map[string]string{
				"agentloop.io/issue": "77",
			}},
			Status: JobStatus{Active: 1},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(JobList{Items: items})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:    newTestClient(t, ts.URL),
		Namespace: "agentloop",
		LoopName:  "acme",
	}
	got, err := d.Adopt(context.Background())
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if info, ok := got[42]; !ok || info.Match != "issue-lane" {
		t.Errorf("issue 42 = %+v, want Match=issue-lane", info)
	}
	if info, ok := got[77]; !ok || info.Match != "pre-852" {
		t.Errorf("issue 77 (missing kind label) = %+v, want Match=pre-852 for rollout compat", info)
	}
	for _, info := range got {
		if info.Match == "answer-lane" {
			t.Fatalf("Adopt returned answer-lane Job: %+v", got)
		}
	}
}

// TestJobDispatcherStartStampsKindAnswer: StartSpec.Kind must appear as the
// agentloop.io/kind label on both the Job and its Pod template, so Adopt
// on the next tick can filter it out (issue #852).
func TestJobDispatcherStartStampsKindAnswer(t *testing.T) {
	var lastJob Job
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		var j Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastJob = j
		_ = json.NewEncoder(w).Encode(j)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:          newTestClient(t, ts.URL),
		Namespace:       "agentloop",
		LoopName:        "acme",
		AgentloopBinary: "/usr/local/bin/agentloop",
		Template: PodSpec{
			"restartPolicy": "Never",
			"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
		},
		PollInterval: time.Second,
		liveCache:    newLiveCache(),
	}
	runDir := t.TempDir()
	spec := agent.StartSpec{
		Config:     &agent.Config{Agent: "claude", Timeout: 1800},
		Session:    "agentloop-acme-issue-42-answer",
		CloneDir:   "/data/agentloop/acme/issues/42",
		PromptPath: filepath.Join(runDir, "prompt.md"),
		OutputPath: filepath.Join(runDir, "output.json"),
		StderrPath: filepath.Join(runDir, "stderr"),
		Kind:       agent.KindAnswer,
	}
	if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := lastJob.Metadata.Labels[kindLabel]; got != agent.KindAnswer {
		t.Errorf("Job kind label = %q, want %q", got, agent.KindAnswer)
	}
	if got := lastJob.Spec.Template.Metadata.Labels[kindLabel]; got != agent.KindAnswer {
		t.Errorf("template kind label = %q, want %q", got, agent.KindAnswer)
	}
}

func TestJobDispatcherCleanupDeletesJob(t *testing.T) {
	// Cleanup must issue a DELETE for the worker Job named in info.Match so
	// a finished (Failed or Complete) Job is removed from kubectl right
	// away, not after the full ttlSecondsAfterFinished window (issue #430).
	var gotMethod, gotPath string
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.RequestURI()
		w.WriteHeader(http.StatusOK)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	if err := d.Cleanup(context.Background(), lock.Info{Match: "agentloop-acme-issue-7-run-X"}); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if gotMethod != http.MethodDelete {
		t.Errorf("method = %q, want DELETE", gotMethod)
	}
	if !strings.Contains(gotPath, "/agentloop-acme-issue-7-run-X") {
		t.Errorf("path %q missing the Job name", gotPath)
	}
	// Background propagation makes the API server tear down the Pod alongside
	// the Job — otherwise the Pod would linger as orphaned (issue #430).
	if !strings.Contains(gotPath, "propagationPolicy=Background") {
		t.Errorf("path %q missing propagationPolicy=Background", gotPath)
	}
}

func TestJobDispatcherCleanupEmptyMatchIsNoop(t *testing.T) {
	// An empty info.Match means the runner never recorded a worker name
	// (lockfile was never written, or already cleared) — Cleanup must
	// not even contact the API server, let alone return an error.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("Cleanup with empty Match should not call the API server: %s %s", r.Method, r.URL.Path)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	if err := d.Cleanup(context.Background(), lock.Info{}); err != nil {
		t.Fatalf("Cleanup(empty) = %v, want nil", err)
	}
}

func TestJobDispatcherCleanupMissingJobIsNotError(t *testing.T) {
	// A Job that has already been GC'd by the TTL controller (or by a
	// previous finishOne pass after a leader rollover) returns NotFound;
	// Cleanup must swallow that so the runner's best-effort log line is
	// not spammed with benign 404s.
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, "NotFound", "gone")
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	if err := d.Cleanup(context.Background(), lock.Info{Match: "already-gone"}); err != nil {
		t.Fatalf("Cleanup of a missing Job should not surface an error, got %v", err)
	}
}

func TestJobDispatcherAdoptListErrorPropagates(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusInternalServerError, "ServerError", "kaput")
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:    newTestClient(t, ts.URL),
		Namespace: "agentloop",
		LoopName:  "acme",
	}
	if _, err := d.Adopt(context.Background()); err == nil {
		t.Fatal("Adopt should propagate a List error so the runner can log it")
	}
}

// classifyHandler returns a mux that serves the Pod list at
// /api/v1/namespaces/.../pods and the Job at /apis/batch/v1/namespaces/.../jobs.
// pods is the fake list of Pods returned for the job-name selector; jobConds
// is the JobStatus.Conditions returned when the dispatcher falls back to the
// Job-level check (after the Pod check yields no infra signal).
func classifyHandler(t *testing.T, pods []Pod, jobConds []JobCondition) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(podList{Items: pods})
	})
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Job{
			Metadata: ObjectMeta{Name: "j"},
			Status:   JobStatus{Conditions: jobConds},
		})
	})
	return mux
}

func TestJobDispatcherClassifyImagePullBackOff(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Pending",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "ImagePullBackOff",
					Message: "Back-off pulling image \"missing/img:1\"",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "ImagePullBackOff" {
		t.Errorf("Reason = %q, want ImagePullBackOff", sf.Reason)
	}
	if sf.AgentStarted {
		t.Errorf("AgentStarted = true, want false (container never ran)")
	}
	if !strings.Contains(sf.Message, "Back-off pulling") {
		t.Errorf("Message = %q, expected the kubelet message", sf.Message)
	}
}

func TestJobDispatcherClassifyContainerRanIsNotInfra(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1, Reason: "Error",
				}},
			}},
		},
	}}
	// Even a Job condition that looks like an infra failure must NOT win
	// over an observable agent run.
	ts := httptest.NewServer(classifyHandler(t, pods,
		[]JobCondition{{Type: "Failed", Status: "True", Reason: "BackoffLimitExceeded"}}))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	_, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil {
		t.Fatalf("Classify err: %v", err)
	}
	if ok {
		t.Errorf("Classify ok = true, want false (agent ran and exited non-zero)")
	}
}

// TestJobDispatcherClassifyOOMKilled: a worker container the kernel OOM-killed
// (exit 137, reason OOMKilled) must be surfaced as a signalled failure
// (ok=true) with Reason "OOMKilled" so the loop routes it to its own bounded
// OOM handler instead of the agent-restart budget (issue #1175). Contrast with
// TestJobDispatcherClassifyContainerRanIsNotInfra: a plain non-zero exit stays
// ok=false and falls through to agent-retry.
func TestJobDispatcherClassifyOOMKilled(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 137, Reason: "OOMKilled",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil {
		t.Fatalf("Classify err: %v", err)
	}
	if !ok {
		t.Errorf("Classify ok = false, want true (OOM is a signalled failure)")
	}
	if sf.Reason != "OOMKilled" {
		t.Errorf("sf.Reason = %q, want OOMKilled", sf.Reason)
	}
	if !sf.AgentStarted {
		t.Errorf("sf.AgentStarted = false, want true")
	}
}

func TestJobDispatcherClassifyMissingDevcontainerConfig(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1,
					Reason:   "Error",
					Message:  "error: no Dockerfile or devcontainer.json found: no fallback image has been specified",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil {
		t.Fatalf("Classify err: %v", err)
	}
	if ok {
		t.Errorf("Classify ok = true, want false (agent/config failure)")
	}
	if sf.Reason != "MissingDevcontainerConfig" {
		t.Errorf("sf.Reason = %q, want MissingDevcontainerConfig", sf.Reason)
	}
	if !strings.Contains(sf.Message, "devcontainer mode") {
		t.Errorf("sf.Message = %q, want devcontainer explanation", sf.Message)
	}
}

func TestJobDispatcherClassifyDeadlineExceededBeforeStart(t *testing.T) {
	// No Pods reported (the Pod was GC'd or never recorded a containerStatus
	// before the kubelet noticed the Job deadline). The Job condition is the
	// strongest signal we still have.
	ts := httptest.NewServer(classifyHandler(t, nil,
		[]JobCondition{{Type: "Failed", Status: "True", Reason: "DeadlineExceeded",
			Message: "Job was active longer than specified deadline"}}))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "DeadlineExceeded" {
		t.Errorf("Reason = %q, want DeadlineExceeded", sf.Reason)
	}
	if sf.AgentStarted {
		t.Errorf("AgentStarted = true, want false")
	}
	if sf.Timeout {
		t.Errorf("Timeout = true, want false (the agent never started, so this is an infra start-failure, not a mid-flight timeout)")
	}
}

// TestJobDispatcherClassifyDeadlineExceededAfterStart: the container reached
// Terminated AND the Job carries Failed/DeadlineExceeded — the worker ran but
// was killed mid-flight by activeDeadlineSeconds. The classifier must surface
// this as a distinct Timeout signal (AgentStarted=true, Timeout=true) so the
// loop runner can resume the same acpx session against its own MaxTimeouts
// budget instead of treating it as a generic agent failure. See issue #298.
func TestJobDispatcherClassifyDeadlineExceededAfterStart(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 143, // SIGTERM
					Reason:   "Error",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods,
		[]JobCondition{{Type: "Failed", Status: "True", Reason: "DeadlineExceeded",
			Message: "Job was active longer than specified deadline"}}))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want ok=true", ok, err)
	}
	if sf.Reason != "DeadlineExceeded" {
		t.Errorf("Reason = %q, want DeadlineExceeded", sf.Reason)
	}
	if !sf.AgentStarted {
		t.Errorf("AgentStarted = false, want true (the worker container did run)")
	}
	if !sf.Timeout {
		t.Errorf("Timeout = false, want true (the run was killed mid-flight)")
	}
}

func TestJobDispatcherClassifyUnschedulable(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Pending",
			Conditions: []PodCondition{{
				Type:    "PodScheduled",
				Status:  "False",
				Reason:  "Unschedulable",
				Message: "0/3 nodes are available: 3 Insufficient cpu.",
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "Unschedulable" {
		t.Errorf("Reason = %q, want Unschedulable", sf.Reason)
	}
}

func TestJobDispatcherClassifyEvicted(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase:   "Failed",
			Reason:  "Evicted",
			Message: "The node was low on resource: memory.",
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "Evicted" {
		t.Errorf("Reason = %q, want Evicted", sf.Reason)
	}
}

func TestJobDispatcherClassifyContainerRunning(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Running",
			ContainerStatuses: []ContainerStatus{{
				Name:  "worker",
				State: ContainerState{Running: &ContainerStateRunning{StartedAt: "2026-01-01T00:00:00Z"}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	_, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil {
		t.Fatalf("Classify err: %v", err)
	}
	if ok {
		t.Errorf("Classify ok = true, want false (agent is still running)")
	}
}

func TestJobDispatcherClassifyEmptyMatch(t *testing.T) {
	d := &JobDispatcher{Namespace: "agentloop"}
	_, ok, err := d.Classify(context.Background(), lock.Info{})
	if err != nil {
		t.Fatalf("Classify err: %v", err)
	}
	if ok {
		t.Errorf("Classify ok = true for empty info, want false")
	}
}

func TestJobDispatcherClassifyFailedMountInPodMessage(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase:   "Pending",
			Message: "MountVolume.SetUp failed for volume \"loop-config\": configmap \"missing\" not found",
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "FailedMount" {
		t.Errorf("Reason = %q, want FailedMount", sf.Reason)
	}
	if !strings.Contains(sf.Message, "MountVolume") {
		t.Errorf("Message = %q, expected MountVolume diagnostic", sf.Message)
	}
}

func TestJobDispatcherClassifyInitContainerFailed(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Pending",
			InitContainerStatuses: []ContainerStatus{{
				Name: "doctor",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1,
					Reason:   "Error",
					Message:  "claude CLI not found on PATH",
				}},
			}},
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "PodInitializing",
					Message: "Waiting for init containers to complete",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "Error" {
		t.Errorf("Reason = %q, want Error", sf.Reason)
	}
	if !strings.Contains(sf.Message, "Init container \"doctor\" failed (exit 1)") || !strings.Contains(sf.Message, "claude CLI not found") {
		t.Errorf("Message = %q, expected doctor failure description", sf.Message)
	}
}

func TestJobDispatcherClassifyInitContainerWaiting(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Pending",
			InitContainerStatuses: []ContainerStatus{{
				Name: "inject-agentloop",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "ImagePullBackOff",
					Message: "Back-off pulling image ghcr.io/guettli/agentloop:latest",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "ImagePullBackOff" {
		t.Errorf("Reason = %q, want ImagePullBackOff", sf.Reason)
	}
	if !strings.Contains(sf.Message, "Init container \"inject-agentloop\" waiting") {
		t.Errorf("Message = %q, expected init container waiting description", sf.Message)
	}
}

// TestJobDispatcherClassifyInitContainerCreatingNotInfra: an init container
// that is still pulling its image / building (Waiting reason
// "ContainerCreating") is a normal in-progress state, NOT an infra failure —
// Classify must return ok=false so the watchdog's fast-fail (issue #746
// follow-up) does not kill a healthy run whose init pull is merely slow.
func TestJobDispatcherClassifyInitContainerCreatingNotInfra(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Pending",
			InitContainerStatuses: []ContainerStatus{{
				Name: "clone-repo",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "ContainerCreating",
					Message: "",
				}},
			}},
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason: "PodInitializing",
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil {
		t.Fatalf("Classify err = %v", err)
	}
	if ok {
		t.Errorf("Classify ok = true (sf=%+v), want false: ContainerCreating is transient, not an infra failure", sf)
	}
}

// TestJobDispatcherClassifyInitContainerConfigError: the real #746 scenario —
// an init container wedged on a missing pull secret (CreateContainerConfigError)
// IS an infra failure, and the reason/message are surfaced.
func TestJobDispatcherClassifyInitContainerConfigError(t *testing.T) {
	pods := []Pod{{
		Status: PodStatus{
			Phase: "Pending",
			InitContainerStatuses: []ContainerStatus{{
				Name: "envbuilder-docker-config",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "CreateContainerConfigError",
					Message: `secret "ghcr-pull" not found`,
				}},
			}},
		},
	}}
	ts := httptest.NewServer(classifyHandler(t, pods, nil))
	defer ts.Close()
	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	sf, ok, err := d.Classify(context.Background(), lock.Info{Match: "j"})
	if err != nil || !ok {
		t.Fatalf("Classify = (_, %v, %v), want infra=true", ok, err)
	}
	if sf.Reason != "CreateContainerConfigError" {
		t.Errorf("Reason = %q, want CreateContainerConfigError", sf.Reason)
	}
	if !strings.Contains(sf.Message, "ghcr-pull") {
		t.Errorf("Message = %q, expected the missing-secret detail", sf.Message)
	}
}

// diagnosticsHandler serves the three endpoints Diagnostics touches: the
// namespace's pod list (job-name selector), the individual pod-log endpoint,
// and the events list (field selector). The optional podLog and events
// fixtures drive the two happy paths; a logStatus of 400/404 lets a test
// simulate "container waiting" and "Pod gone".
func diagnosticsHandler(t *testing.T, pods []Pod, podLog string, logStatus int, podEvents, jobEvents []Event) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/log") {
			if logStatus != 0 && logStatus != http.StatusOK {
				writeAPIError(w, logStatus, "container-waiting", "waiting")
				return
			}
			_, _ = w.Write([]byte(podLog))
			return
		}
		if strings.Contains(r.URL.Path, "/events") {
			// pods list also hits this handler on /api/v1/namespaces/.../events,
			// but the URL path itself has /events only for the events endpoint.
			sel := r.URL.Query().Get("fieldSelector")
			if strings.Contains(sel, "involvedObject.kind=Pod") {
				_ = json.NewEncoder(w).Encode(eventList{Items: podEvents})
				return
			}
			if strings.Contains(sel, "involvedObject.kind=Job") {
				_ = json.NewEncoder(w).Encode(eventList{Items: jobEvents})
				return
			}
			_ = json.NewEncoder(w).Encode(eventList{})
			return
		}
		// Falls through to the pod list at /api/v1/namespaces/{ns}/pods.
		if strings.Contains(r.URL.Path, "/pods") {
			_ = json.NewEncoder(w).Encode(podList{Items: pods})
			return
		}
		writeAPIError(w, http.StatusNotFound, "NotFound", r.URL.Path)
	})
	return mux
}

func TestJobDispatcherDiagnosticsCollectsLogAndEvents(t *testing.T) {
	pods := []Pod{{
		Metadata: ObjectMeta{Name: "worker-pod-1"},
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1, Reason: "Error",
				}},
			}},
		},
	}}
	podEvents := []Event{{
		Type: "Warning", Reason: "BackOff",
		Message:       "Back-off restarting failed container",
		LastTimestamp: "2026-01-02T03:04:05Z", Count: 3,
	}}
	jobEvents := []Event{{
		Type: "Warning", Reason: "BackoffLimitExceeded",
		Message:       "Job has reached the specified backoff limit",
		LastTimestamp: "2026-01-02T03:04:10Z",
	}}
	ts := httptest.NewServer(diagnosticsHandler(t, pods, "hello\nworld\n", http.StatusOK, podEvents, jobEvents))
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	diag, err := d.Diagnostics(context.Background(), lock.Info{Match: "worker-job"})
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	if diag.PodName != "worker-pod-1" {
		t.Errorf("PodName = %q, want worker-pod-1", diag.PodName)
	}
	if diag.ContainerName != "worker" {
		t.Errorf("ContainerName = %q, want worker", diag.ContainerName)
	}
	if string(diag.PodLog) != "hello\nworld\n" {
		t.Errorf("PodLog = %q, want %q", diag.PodLog, "hello\nworld\n")
	}
	if diag.PodLogTruncated {
		t.Errorf("PodLogTruncated = true, want false for a short log")
	}
	if len(diag.Events) != 2 {
		t.Fatalf("Events = %d entries, want 2 (BackOff + BackoffLimitExceeded)", len(diag.Events))
	}
	// The Pod event carries a count > 1 so its line should end with "(x3)".
	if !strings.Contains(diag.Events[0], "(x3)") {
		t.Errorf("first event line missing count marker: %q", diag.Events[0])
	}
	if !strings.Contains(diag.Events[1], "BackoffLimitExceeded") {
		t.Errorf("second event line missing Job event: %q", diag.Events[1])
	}
}

func TestJobDispatcherDiagnosticsSkipsLogWhenContainerWaiting(t *testing.T) {
	pods := []Pod{{
		Metadata: ObjectMeta{Name: "worker-pod-1"},
		Status: PodStatus{
			Phase: "Pending",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "ImagePullBackOff",
					Message: "Back-off pulling image",
				}},
			}},
		},
	}}
	events := []Event{{
		Type: "Warning", Reason: "Failed",
		Message: "Failed to pull image \"missing/img:1\"",
	}}
	ts := httptest.NewServer(diagnosticsHandler(t, pods, "", http.StatusBadRequest, events, nil))
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	diag, err := d.Diagnostics(context.Background(), lock.Info{Match: "worker-job"})
	if err != nil {
		t.Fatalf("Diagnostics on ImagePullBackOff should not surface an error, got %v", err)
	}
	if len(diag.PodLog) != 0 {
		t.Errorf("PodLog should be empty when the container is still Waiting, got %q", diag.PodLog)
	}
	if len(diag.Events) == 0 {
		t.Fatal("Events should still be captured when the log endpoint is unavailable")
	}
	if !strings.Contains(diag.Events[0], "Failed to pull image") {
		t.Errorf("event line missing pull failure: %q", diag.Events[0])
	}
}

// TestJobDispatcherDiagnosticsFetchesLogInGRPCMode verifies that a grpc-mode
// (PV-free) dispatcher fetches the container log like any other worker — the
// old virtual-node skip has been removed now that the API server can proxy
// those logs (issue #1176).
func TestJobDispatcherDiagnosticsFetchesLogInGRPCMode(t *testing.T) {
	pods := []Pod{{
		Metadata: ObjectMeta{Name: "worker-pod-1"},
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1, Reason: "Error",
				}},
			}},
		},
	}}
	events := []Event{{
		Type: "Warning", Reason: "BackOff",
		Message: "Back-off restarting failed container",
	}}
	ts := httptest.NewServer(diagnosticsHandler(t, pods, "hello\nworld\n", http.StatusOK, events, nil))
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop", GRPC: &GRPCWorkerConfig{}}
	diag, err := d.Diagnostics(context.Background(), lock.Info{Match: "worker-job"})
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	if string(diag.PodLog) != "hello\nworld\n" {
		t.Errorf("PodLog = %q, want %q — grpc mode should fetch the container log", diag.PodLog, "hello\nworld\n")
	}
	if diag.PodLogUnavailable != "" {
		t.Errorf("PodLogUnavailable should be empty when the log was fetched, got %q", diag.PodLogUnavailable)
	}
	if len(diag.Events) == 0 {
		t.Fatal("Events should still be collected")
	}
	if !strings.Contains(diag.Events[0], "Back-off restarting") {
		t.Errorf("event line missing BackOff: %q", diag.Events[0])
	}
}

// TestJobDispatcherDiagnosticsRecordsLogFetchFailure verifies that a genuine
// log-endpoint failure (e.g. a 502 from the log proxy) is recorded in
// PodLogUnavailable without surfacing a hard error, and that Events are still
// collected (issue #1176).
func TestJobDispatcherDiagnosticsRecordsLogFetchFailure(t *testing.T) {
	pods := []Pod{{
		Metadata: ObjectMeta{Name: "worker-pod-1"},
		Status: PodStatus{
			Phase: "Failed",
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1, Reason: "Error",
				}},
			}},
		},
	}}
	events := []Event{{
		Type: "Warning", Reason: "BackOff",
		Message: "Back-off restarting failed container",
	}}
	ts := httptest.NewServer(diagnosticsHandler(t, pods, "", http.StatusBadGateway, events, nil))
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	diag, err := d.Diagnostics(context.Background(), lock.Info{Match: "worker-job"})
	if err != nil {
		t.Fatalf("Diagnostics should not surface a hard error on a log-fetch failure, got %v", err)
	}
	if len(diag.PodLog) != 0 {
		t.Errorf("PodLog should be empty after a fetch failure, got %q", diag.PodLog)
	}
	if diag.PodLogUnavailable == "" {
		t.Error("PodLogUnavailable should explain why the container log is missing")
	}
	if len(diag.Events) == 0 {
		t.Fatal("Events should still be collected despite the log-fetch failure")
	}
	if !strings.Contains(diag.Events[0], "Back-off restarting") {
		t.Errorf("event line missing BackOff: %q", diag.Events[0])
	}
}

func TestJobDispatcherDiagnosticsFetchesInitContainerLogWhenMainLogEmpty(t *testing.T) {
	pods := []Pod{{
		Metadata: ObjectMeta{Name: "worker-pod-1"},
		Status: PodStatus{
			Phase: "Failed",
			InitContainerStatuses: []ContainerStatus{{
				Name: "inject-agentloop",
				State: ContainerState{Terminated: &ContainerStateTerminated{
					ExitCode: 1, Reason: "Error",
				}},
			}},
			ContainerStatuses: []ContainerStatus{{
				Name: "worker",
				State: ContainerState{Waiting: &ContainerStateWaiting{
					Reason:  "PodInitializing",
					Message: "Waiting for init containers to complete",
				}},
			}},
		},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(podList{Items: pods})
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods/worker-pod-1/log", func(w http.ResponseWriter, r *http.Request) {
		container := r.URL.Query().Get("container")
		if container == "worker" {
			writeAPIError(w, http.StatusBadRequest, "BadRequest", "container is waiting to start")
			return
		}
		if container == "inject-agentloop" {
			_, _ = w.Write([]byte("init container error details\n"))
			return
		}
		writeAPIError(w, http.StatusNotFound, "NotFound", container)
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/events", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(eventList{})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{Client: newTestClient(t, ts.URL), Namespace: "agentloop"}
	diag, err := d.Diagnostics(context.Background(), lock.Info{Match: "worker-job"})
	if err != nil {
		t.Fatalf("Diagnostics failed: %v", err)
	}
	if !strings.Contains(string(diag.PodLog), "init container error details") {
		t.Errorf("PodLog = %q, want it to contain init container log", string(diag.PodLog))
	}
}

func TestJobDispatcherDiagnosticsEmptyMatchIsNoop(t *testing.T) {
	d := &JobDispatcher{Namespace: "agentloop"}
	diag, err := d.Diagnostics(context.Background(), lock.Info{})
	if err != nil {
		t.Fatalf("Diagnostics(empty) err = %v, want nil", err)
	}
	if diag.PodName != "" || diag.PodLog != nil || len(diag.Events) != 0 {
		t.Errorf("Diagnostics(empty) should return a zero value, got %+v", diag)
	}
}

func TestFormatEventLine(t *testing.T) {
	line := formatEventLine(Event{
		Type: "Warning", Reason: "BackOff",
		Message:       "Back-off restarting",
		LastTimestamp: "2026-01-02T03:04:05Z",
		Count:         5,
	})
	if !strings.Contains(line, "2026-01-02T03:04:05Z") {
		t.Errorf("line %q missing timestamp", line)
	}
	if !strings.Contains(line, "Warning") || !strings.Contains(line, "BackOff") {
		t.Errorf("line %q missing type/reason", line)
	}
	if !strings.HasSuffix(line, "(x5)") {
		t.Errorf("line %q should end with (x5)", line)
	}
	// A single-shot event has no (x1) suffix.
	single := formatEventLine(Event{Type: "Normal", Reason: "Scheduled", Message: "ok", Count: 1})
	if strings.Contains(single, "(x") {
		t.Errorf("single-shot event should not carry a count marker: %q", single)
	}
}

func TestGetPodLogCapturesTailNotHead(t *testing.T) {
	// A worker log whose failure is on the LAST line, preceded by a lot of
	// build noise — the devcontainer shape that used to hide the real error.
	var full strings.Builder
	for i := range 5000 {
		full.WriteString("Get:")
		full.WriteString(itoa(i))
		full.WriteString(" building noise line padding padding padding\n")
	}
	full.WriteString("exec: /usr/local/bin/agentloop: not found\n")

	var gotQuery url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		// Emulate the API server honouring tailLines: return only the last N.
		lines := strings.SplitAfter(full.String(), "\n")
		if tl := r.URL.Query().Get("tailLines"); tl != "" {
			n := atoiSafe(tl)
			if n > 0 && n < len(lines) {
				lines = lines[len(lines)-n:]
			}
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Join(lines, "")))
	}))
	defer ts.Close()
	client := newTestClient(t, ts.URL)

	const tailBytes = 4 * 1024
	body, err := client.GetPodLog(context.Background(), "agentloop", "worker-pod", "worker", 4000, tailBytes)
	if err != nil {
		t.Fatalf("GetPodLog: %v", err)
	}

	// It must ask for the tail by lines, never the head by bytes.
	if gotQuery.Get("tailLines") != "4000" {
		t.Errorf("tailLines query = %q, want 4000", gotQuery.Get("tailLines"))
	}
	if gotQuery.Has("limitBytes") {
		t.Errorf("limitBytes must not be set (it truncates the head): %q", gotQuery.Get("limitBytes"))
	}
	// The captured tail must contain the actual failure line...
	if !strings.Contains(string(body), "exec: /usr/local/bin/agentloop: not found") {
		t.Errorf("captured log dropped the failure line; got last 120 bytes: %q", lastString(string(body), 120))
	}
	// ...and be bounded to the byte budget.
	if int64(len(body)) > tailBytes {
		t.Errorf("captured %d bytes, want <= %d", len(body), tailBytes)
	}
}

func TestLastBytesKeepsTail(t *testing.T) {
	in := []byte("0123456789")
	if got := lastBytes(in, 4); string(got) != "6789" {
		t.Errorf("lastBytes(_, 4) = %q, want 6789", got)
	}
	if got := lastBytes(in, 0); string(got) != "0123456789" {
		t.Errorf("lastBytes(_, 0) should be unbounded, got %q", got)
	}
	if got := lastBytes(in, 100); string(got) != "0123456789" {
		t.Errorf("lastBytes(_, 100) over-length should return all, got %q", got)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func atoiSafe(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func lastString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// liveTestServer serves one Job (always Active) and one Pod whose PodScheduled
// condition the caller controls, which is all Live needs to decide whether a
// run is queued or genuinely alive.
func liveTestServer(t *testing.T, cond PodCondition) (*httptest.Server, *int) {
	t.Helper()
	podCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/agentloop/jobs/", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(Job{Status: JobStatus{Active: 1}})
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods", func(w http.ResponseWriter, _ *http.Request) {
		podCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []Pod{{
				Metadata: ObjectMeta{Name: "worker-job-abc"},
				Status:   PodStatus{Phase: "Pending", Conditions: []PodCondition{cond}},
			}},
		})
	})
	return httptest.NewServer(mux), &podCalls
}

func liveTestDispatcher(t *testing.T, url string, now time.Time) *JobDispatcher {
	t.Helper()
	return &JobDispatcher{
		Client:             newTestClient(t, url),
		Namespace:          "agentloop",
		LoopName:           "acme",
		PollInterval:       time.Second,
		UnschedulableGrace: 2 * time.Minute,
		Now:                func() time.Time { return now },
		scheduled:          map[string]bool{},
	}
}

// TestLiveReportsLongUnschedulablePodAsDead: a Pod the scheduler has refused to
// place for longer than the grace period is not going to start on its own, and
// every minute it waits comes off its own activeDeadlineSeconds. Live must hand
// it back to the loop runner now so it can be re-queued as capacity
// backpressure instead of dying of DeadlineExceeded much later (issue #1086).
func TestLiveReportsLongUnschedulablePodAsDead(t *testing.T) {
	now := time.Date(2026, 8, 20, 16, 0, 0, 0, time.UTC)
	ts, _ := liveTestServer(t, PodCondition{
		Type:               "PodScheduled",
		Status:             "False",
		Reason:             "Unschedulable",
		Message:            "0/1 nodes are available: 1 Insufficient memory.",
		LastTransitionTime: now.Add(-5 * time.Minute).Format(time.RFC3339),
	})
	defer ts.Close()

	d := liveTestDispatcher(t, ts.URL, now)
	if d.Live(lock.Info{Match: "worker-job"}) {
		t.Fatal("Live = true for a Pod unschedulable for 5m, want false (grace is 2m)")
	}
}

// TestLiveKeepsBrieflyUnschedulablePodAlive: a Pod that has been waiting for
// less than the grace period is just a normal scheduling delay — another worker
// is about to exit and free the memory. Cutting that run short would turn every
// transient queue into a re-dispatch.
func TestLiveKeepsBrieflyUnschedulablePodAlive(t *testing.T) {
	now := time.Date(2026, 8, 20, 16, 0, 0, 0, time.UTC)
	ts, _ := liveTestServer(t, PodCondition{
		Type:               "PodScheduled",
		Status:             "False",
		Reason:             "Unschedulable",
		LastTransitionTime: now.Add(-30 * time.Second).Format(time.RFC3339),
	})
	defer ts.Close()

	d := liveTestDispatcher(t, ts.URL, now)
	if !d.Live(lock.Info{Match: "worker-job"}) {
		t.Fatal("Live = false for a Pod unschedulable for 30s, want true (grace is 2m)")
	}
}

// TestLiveSkipsPodLookupOnceScheduled: a placed Pod can never become
// unschedulable again, so Live must memoise that and stop listing Pods — the
// extra API call is meant to be paid once per run while it is pending, not on
// every liveness check of every running worker.
func TestLiveSkipsPodLookupOnceScheduled(t *testing.T) {
	now := time.Date(2026, 8, 20, 16, 0, 0, 0, time.UTC)
	ts, podCalls := liveTestServer(t, PodCondition{
		Type:               "PodScheduled",
		Status:             "True",
		LastTransitionTime: now.Add(-time.Minute).Format(time.RFC3339),
	})
	defer ts.Close()

	d := liveTestDispatcher(t, ts.URL, now)
	for i := range 3 {
		if !d.Live(lock.Info{Match: "worker-job"}) {
			t.Fatalf("Live = false on call %d for a scheduled Pod, want true", i+1)
		}
		d.liveCache = newLiveCache() // defeat the short-lived liveness cache
	}
	if *podCalls != 1 {
		t.Errorf("pod list calls = %d, want 1 (result must be memoised after PodScheduled=True)", *podCalls)
	}
}

// TestLiveTolerantOfUnreadablePodState: an unparseable transition timestamp
// must not cut a run short. Live falls back to "still live" and leaves the
// outcome to the pre-existing DeadlineExceeded path.
func TestLiveTolerantOfUnreadablePodState(t *testing.T) {
	now := time.Date(2026, 8, 20, 16, 0, 0, 0, time.UTC)
	ts, _ := liveTestServer(t, PodCondition{
		Type:               "PodScheduled",
		Status:             "False",
		Reason:             "Unschedulable",
		LastTransitionTime: "not-a-timestamp",
	})
	defer ts.Close()

	d := liveTestDispatcher(t, ts.URL, now)
	if !d.Live(lock.Info{Match: "worker-job"}) {
		t.Fatal("Live = false for a Pod with an unparseable condition timestamp, want true")
	}
}

// TestOverlayWorkerCommandGRPC verifies the PV-free dispatch: with a
// GRPCWorkerConfig the worker gets the grpc backend, its clone inputs, and the
// RunStore endpoint/token env — and NOT --acpx-config (it fetches config from
// the store).
func TestOverlayWorkerCommandGRPC(t *testing.T) {
	template := PodSpec{
		"restartPolicy": "Never",
		"containers": []any{
			map[string]any{"name": "worker", "image": "img", "env": []any{}},
		},
	}
	issue := agent.Issue{Number: 42}
	spec := agent.StartSpec{
		Session:    "s",
		CloneDir:   "/w/issues/42",
		PromptPath: "/w/issues/42.meta/run-1/prompt.md",
		OutputPath: "/w/issues/42.meta/run-1/output.json",
		StderrPath: "/w/issues/42.meta/run-1/stderr",
	}
	grpc := &GRPCWorkerConfig{
		RepoURL:          "https://forge/acme/repo.git",
		HeadBranch:       "main",
		CredentialHelper: "!'/agentloop-bin/agentloop' git-credential",
		Endpoint:         "agentloop-runstore.agentloop.svc:8090",
	}

	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", "/w/issues/42.meta/run-1/acpx-config", issue, spec, grpc)
	c0, _ := out["containers"].([]any)[0].(map[string]any)
	args, _ := c0["args"].([]string)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--repo-url https://forge/acme/repo.git",
		"--head-branch main",
		"--git-credential-helper !'/agentloop-bin/agentloop' git-credential",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, "--acpx-config") {
		t.Errorf("grpc mode must not pass --acpx-config; got %q", joined)
	}

	envs, _ := c0["env"].([]any)
	got := map[string]string{}
	for _, e := range envs {
		m, _ := e.(map[string]any)
		name, _ := m["name"].(string)
		val, _ := m["value"].(string)
		got[name] = val
	}
	if got["RUNSTORE_ENDPOINT"] != "agentloop-runstore.agentloop.svc:8090" {
		t.Errorf("RUNSTORE_ENDPOINT = %q", got["RUNSTORE_ENDPOINT"])
	}
	if got["RUNSTORE_TOKEN_FILE"] != RunStoreTokenFile {
		t.Errorf("RUNSTORE_TOKEN_FILE = %q, want %q", got["RUNSTORE_TOKEN_FILE"], RunStoreTokenFile)
	}
	if _, has := got["RUNSTORE_TOKEN"]; has {
		t.Error("worker env still carries the shared RUNSTORE_TOKEN")
	}
}

// TestWatchdogGraceOrdersTimeouts pins the invariant issue #1327 was about, by
// dispatching a real Job per worker shape and reading its deadline back: the
// worker's own wind-down must come first, the leader's watchdog second and
// Kubernetes' hard kill last. Before the fix the leader's threshold was the bare
// budget, so on a devcontainer repo — where the image is built inside the Pod,
// minutes before the agent's budget even starts ticking — the watchdog beat the
// worker's graceful wind-down every time and escalated healthy runs to
// NeedSupervisor.
func TestWatchdogGraceOrdersTimeouts(t *testing.T) {
	const budgetSecs = 1800
	const budget = budgetSecs * time.Second
	for _, tc := range []struct {
		name         string
		grpc         bool
		devcontainer bool
		wantGrace    time.Duration
	}{
		{"pv worker", false, false, 3 * time.Minute},
		{"pv-free worker", true, false, 3*time.Minute + 120*time.Second},
		{"devcontainer pv worker", false, true, 3*time.Minute + 600*time.Second},
		{
			// The sharedinbox shape: the in-Pod envbuilder build runs before
			// the agent, so the leader must not charge it to the agent.
			"devcontainer pv-free worker", true, true,
			3*time.Minute + 120*time.Second + 600*time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lastJob Job
			mux := http.NewServeMux()
			mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					http.Error(w, "wrong method", http.StatusMethodNotAllowed)
					return
				}
				var j Job
				if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				lastJob = j
				_ = json.NewEncoder(w).Encode(j)
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()

			d := &JobDispatcher{
				Client:          newTestClient(t, ts.URL),
				Namespace:       "agentloop",
				LoopName:        "acme",
				AgentloopBinary: "/usr/local/bin/agentloop",
				Template: PodSpec{
					"restartPolicy": "Never",
					"containers":    []any{map[string]any{"name": "worker", "image": "img:1"}},
				},
				PollInterval: time.Second,
				liveCache:    newLiveCache(),
				Devcontainer: tc.devcontainer,
			}
			if tc.grpc {
				d.GRPC = &GRPCWorkerConfig{
					RepoURL:          "https://forge/acme.git",
					HeadBranch:       "main",
					CredentialHelper: "!/bin/true",
					Endpoint:         "runstore:9090",
				}
			}
			// The grace is spelled out above rather than recomputed from the
			// same constants WatchdogGrace uses, so a change to any of them has
			// to be made here too and cannot silently pass.
			grace := d.WatchdogGrace()
			if grace != tc.wantGrace {
				t.Errorf("WatchdogGrace = %s, want %s", grace, tc.wantGrace)
			}
			// The placement term must cover the same wait Live() calls healthy,
			// or the watchdog would escalate a Pod the dispatcher considers to
			// be starting up normally.
			if grace < d.grace() {
				t.Errorf("WatchdogGrace (%s) is under the unschedulable grace (%s)", grace, d.grace())
			}

			runDir := filepath.Join(t.TempDir(), "acme", "issues", "42.meta", "run-20260101T000000Z")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Start(context.Background(), agent.Issue{Number: 42}, agent.StartSpec{
				Config:     &agent.Config{Agent: "claude", Timeout: budgetSecs},
				Session:    "agentloop-acme-issue-42-code",
				CloneDir:   "/data/agentloop/acme/issues/42",
				PromptPath: filepath.Join(runDir, "prompt.md"),
				OutputPath: filepath.Join(runDir, "output.json"),
				StderrPath: filepath.Join(runDir, "stderr"),
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if lastJob.Spec.ActiveDeadlineSeconds == nil {
				t.Fatal("ActiveDeadlineSeconds was not set")
			}

			// The three deadlines, as the deployment actually sees them: the
			// worker's wind-down from its own budget, the leader's watchdog
			// threshold, and the hard kill read back off the dispatched Job.
			watchdog := budget + grace
			hardKill := time.Duration(*lastJob.Spec.ActiveDeadlineSeconds) * time.Second
			if watchdog >= hardKill {
				t.Errorf("watchdog (%s) must fire before the Job deadline (%s)", watchdog, hardKill)
			}
			// A PV worker has no wind-down timer at all (runissue.go returns
			// early on the fs backend), so only assert it where it exists.
			if tc.grpc {
				windDown := budget - config.DefaultWindDown
				if windDown >= watchdog {
					t.Errorf("wind-down (%s) must precede the watchdog (%s)", windDown, watchdog)
				}
				// And it must still precede it for a worker that started as
				// late as the allowance permits — the #1327 failure mode.
				latestStart := grace - time.Duration(workerTerminationGraceSecs)*time.Second
				if latestStart+windDown >= watchdog {
					t.Errorf("a worker starting %s late winds down at %s, past the watchdog threshold (%s)",
						latestStart, latestStart+windDown, watchdog)
				}
			}
		})
	}
}

// TestRunIssueArgsForwardsPreflightCommands: StartSpec.PreflightCommands become
// repeated --preflight-cmd args (in order) for both worker modes, so the worker
// runs the repo's capability probes in workerPreflight before the agent starts.
func TestRunIssueArgsForwardsPreflightCommands(t *testing.T) {
	spec := agent.StartSpec{
		Session:           "s",
		CloneDir:          "/clone",
		PromptPath:        "/p",
		OutputPath:        "/o",
		StderrPath:        "/e",
		PreflightCommands: []string{"task analyze --help", "dart --version"},
	}
	for _, tc := range []struct {
		name string
		grpc *GRPCWorkerConfig
	}{
		{"fs", nil},
		{"grpc", &GRPCWorkerConfig{RepoURL: "u", HeadBranch: "main", CredentialHelper: "!x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := runIssueArgs(agent.Issue{Number: 7}, spec, "", tc.grpc)
			var got []string
			for i := range len(args) - 1 {
				if args[i] == "--preflight-cmd" {
					got = append(got, args[i+1])
				}
			}
			want := []string{"task analyze --help", "dart --version"}
			if len(got) != len(want) {
				t.Fatalf("--preflight-cmd values = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("--preflight-cmd[%d] = %q, want %q", i, got[i], want[i])
				}
			}
		})
	}
}

// TestRunIssueArgsNoPreflightWhenUnset: an empty PreflightCommands adds no
// --preflight-cmd args, so repos that declare none are unchanged.
func TestRunIssueArgsNoPreflightWhenUnset(t *testing.T) {
	args := runIssueArgs(agent.Issue{Number: 1}, agent.StartSpec{Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e"}, "", nil)
	for _, a := range args {
		if a == "--preflight-cmd" {
			t.Fatalf("unexpected --preflight-cmd in %v", args)
		}
	}
}

// The worker overlay must NOT mount anything at $HOME/.acpx or
// $HOME/.acpx/sessions. Those mounts (removed with the PV-mode
// isolateAcpxQueueDir) were kubelet-created root-owned dirs, and acpx's
// `sessions ensure` chmod of the root-owned .acpx/sessions failed with EPERM on
// the uid-1000 worker. PV-free workers have a per-Pod emptyDir $HOME (already
// private) and persist sessions via the RunStore snapshot, so acpx must be left
// to create .acpx and .acpx/sessions itself — as worker-owned dirs it can chmod.
func TestOverlayWorkerCommandAddsNoAcpxMounts(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name":         "worker",
				"image":        "img",
				"env":          []any{map[string]any{"name": "HOME", "value": "/data/home"}},
				"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/data"}},
			},
		},
		"volumes": []any{map[string]any{"name": "data", "emptyDir": map[string]any{}}},
	}
	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", "", agent.Issue{Number: 1}, agent.StartSpec{
		Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
	}, nil)

	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	mounts, _ := c0["volumeMounts"].([]any)
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		mp, _ := mm["mountPath"].(string)
		if strings.Contains(mp, ".acpx") {
			t.Errorf("overlay added a mount under .acpx (%q); acpx must own it, not the kubelet", mp)
		}
	}
	volumes, _ := out["volumes"].([]any)
	for _, v := range volumes {
		vm, _ := v.(map[string]any)
		if vm["name"] == "acpx-home" {
			t.Errorf("overlay added the acpx-home volume; it should be gone with PV-mode")
		}
	}
}

// Same guard as above, for the devcontainer overlay path.
func TestOverlayDevcontainerWorkerAddsNoAcpxMounts(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name":         "worker",
				"image":        "img",
				"env":          []any{map[string]any{"name": "HOME", "value": "/data/home"}},
				"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/data"}},
			},
		},
		"volumes": []any{map[string]any{"name": "data", "emptyDir": map[string]any{}}},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/agentloop-bin/agentloop", "ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 1}, agent.StartSpec{
		Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
	}, nil)

	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	mounts, _ := c0["volumeMounts"].([]any)
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		if mp, _ := mm["mountPath"].(string); strings.Contains(mp, ".acpx") {
			t.Errorf("devcontainer overlay added a mount under .acpx (%q)", mp)
		}
	}
	volumes, _ := out["volumes"].([]any)
	for _, v := range volumes {
		if vm, _ := v.(map[string]any); vm["name"] == "acpx-home" {
			t.Errorf("devcontainer overlay added the acpx-home volume")
		}
	}
}

// The worker template may omit `image` entirely; the daemon then fills in the
// image it is itself running, so the agentloop ref lives in exactly one place --
// the Deployment that pins the daemon (issue #476 / gitops#474).
func TestOverlayWorkerCommandDefaultsImageFromDaemon(t *testing.T) {
	template := PodSpec{
		"containers": []any{map[string]any{"name": "worker"}},
		"initContainers": []any{
			map[string]any{"name": "inject-agentloop"},
			map[string]any{"name": "prep-data"},
		},
	}

	out := overlayWorkerCommand(template, "/bin/agentloop", "", "ghcr.io/guettli/agentloop:v1.2.3", "",
		agent.Issue{Number: 7}, agent.StartSpec{}, nil)

	c0 := out["containers"].([]any)[0].(map[string]any)
	if got := c0["image"]; got != "ghcr.io/guettli/agentloop:v1.2.3" {
		t.Fatalf("container[0].image = %v, want the daemon's image", got)
	}
	for _, icRaw := range out["initContainers"].([]any) {
		ic := icRaw.(map[string]any)
		if got := ic["image"]; got != "ghcr.io/guettli/agentloop:v1.2.3" {
			t.Errorf("initContainer %v image = %v, want the daemon's image", ic["name"], got)
		}
	}
}

// Precedence: an image the template pinned wins over the daemon's, so an operator
// can still run workers on a different build than the daemon.
func TestOverlayWorkerCommandTemplateImageBeatsDefault(t *testing.T) {
	template := PodSpec{
		"containers":     []any{map[string]any{"name": "worker", "image": "ghcr.io/acme/pinned:9"}},
		"initContainers": []any{map[string]any{"name": "prep-data", "image": "ghcr.io/acme/init:9"}},
	}

	out := overlayWorkerCommand(template, "/bin/agentloop", "", "ghcr.io/guettli/agentloop:v1.2.3", "",
		agent.Issue{Number: 7}, agent.StartSpec{}, nil)

	c0 := out["containers"].([]any)[0].(map[string]any)
	if got := c0["image"]; got != "ghcr.io/acme/pinned:9" {
		t.Errorf("container[0].image = %v, want the template's pin", got)
	}
	ic := out["initContainers"].([]any)[0].(map[string]any)
	if got := ic["image"]; got != "ghcr.io/acme/init:9" {
		t.Errorf("initContainer image = %v, want the template's pin", got)
	}
}

// And the per-loop WorkerImage still outranks both, since that is how a loop runs
// in its own per-repo environment.
func TestOverlayWorkerCommandWorkerImageBeatsDefault(t *testing.T) {
	template := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}

	out := overlayWorkerCommand(template, "/bin/agentloop", "ghcr.io/acme/repo-dev:latest",
		"ghcr.io/guettli/agentloop:v1.2.3", "", agent.Issue{Number: 7}, agent.StartSpec{}, nil)

	c0 := out["containers"].([]any)[0].(map[string]any)
	if got := c0["image"]; got != "ghcr.io/acme/repo-dev:latest" {
		t.Errorf("container[0].image = %v, want the per-loop WorkerImage", got)
	}
}

// With no daemon image resolved (resolution failed) and no template image, the
// behaviour is unchanged from before #476: nothing is invented.
func TestOverlayWorkerCommandNoDefaultLeavesImageUnset(t *testing.T) {
	template := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}

	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", "",
		agent.Issue{Number: 7}, agent.StartSpec{}, nil)

	c0 := out["containers"].([]any)[0].(map[string]any)
	if _, set := c0["image"]; set {
		t.Errorf("container[0].image = %v, want unset", c0["image"])
	}
}

// TestOverlayDevcontainerWorkerStripsReadOnlyMounts is the #1405 guard: a
// read-only volumeMount the job template declares on containers[0] must not
// reach envbuilder, which temp-remounts "/" and crash-loops on one (#1187
// redux). Writable mounts must survive untouched.
func TestOverlayDevcontainerWorkerStripsReadOnlyMounts(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "img",
				"env":   []any{map[string]any{"name": "HOME", "value": "/data/home"}},
				"volumeMounts": []any{
					map[string]any{"name": "data", "mountPath": "/data"},
					map[string]any{"name": "toolchain", "mountPath": "/toolchain", "readOnly": true},
					map[string]any{"name": "home", "mountPath": "/home/agentloop", "readOnly": false},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "data", "emptyDir": map[string]any{}},
			map[string]any{"name": "toolchain", "image": map[string]any{"reference": "reg/toolchain@sha256:abc"}},
			map[string]any{"name": "home", "emptyDir": map[string]any{}},
		},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 7},
		agent.StartSpec{Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e"}, nil)

	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	mounts, _ := c0["volumeMounts"].([]any)

	got := map[string]bool{}
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		name, _ := mm["name"].(string)
		got[name] = true
	}
	if got["toolchain"] {
		t.Error("read-only toolchain mount must be stripped: envbuilder crash-loops on it (#1405)")
	}
	if !got["data"] {
		t.Error("writable mount without a readOnly field must survive")
	}
	if !got["home"] {
		t.Error("mount with explicit readOnly:false must survive")
	}
	if len(mounts) != 2 {
		t.Errorf("want 2 surviving mounts, got %d (%v)", len(mounts), got)
	}
}

// TestOverlayDevcontainerWorkerStripsImageVolumeWithoutFlag: an ImageVolume is
// mounted read-only by the kubelet whatever the volumeMount says, so a mount
// that omits readOnly is still fatal to envbuilder and must be stripped.
// Trusting the flag alone would silently re-open #1405.
func TestOverlayDevcontainerWorkerStripsImageVolumeWithoutFlag(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name":  "worker",
				"image": "img",
				"env":   []any{map[string]any{"name": "HOME", "value": "/data/home"}},
				"volumeMounts": []any{
					// No readOnly field at all, but ImageVolume-backed.
					map[string]any{"name": "toolchain", "mountPath": "/toolchain"},
					map[string]any{"name": "data", "mountPath": "/data"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "toolchain", "image": map[string]any{"reference": "reg/toolchain@sha256:abc"}},
			map[string]any{"name": "data", "emptyDir": map[string]any{}},
		},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 8},
		agent.StartSpec{Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e"}, nil)

	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	mounts, _ := c0["volumeMounts"].([]any)
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		if name, _ := mm["name"].(string); name == "toolchain" {
			t.Fatal("ImageVolume-backed mount must be stripped even without readOnly:true (kubelet mounts it read-only regardless)")
		}
	}
	if len(mounts) != 1 {
		t.Errorf("want only the writable data mount to survive, got %d", len(mounts))
	}
}

// TestOverlayDevcontainerWorkerKeepsInitContainerReadOnlyMounts: init containers
// are NOT replaced by envbuilder, so their read-only mounts must survive —
// install-kubectl needs its read-only /toolchain mount to deliver kubectl.
func TestOverlayDevcontainerWorkerKeepsInitContainerReadOnlyMounts(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name": "worker", "image": "img",
				"env":          []any{map[string]any{"name": "HOME", "value": "/data/home"}},
				"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/data"}},
			},
		},
		"initContainers": []any{
			map[string]any{
				"name": "install-kubectl", "image": "img",
				"volumeMounts": []any{
					map[string]any{"name": "toolchain", "mountPath": "/toolchain", "readOnly": true},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "data", "emptyDir": map[string]any{}},
			map[string]any{"name": "toolchain", "image": map[string]any{"reference": "reg/toolchain@sha256:abc"}},
		},
	}
	out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
		"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 9},
		agent.StartSpec{Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e"}, nil)

	inits, _ := out["initContainers"].([]any)
	found := false
	for _, ic := range inits {
		icm, _ := ic.(map[string]any)
		if name, _ := icm["name"].(string); name != "install-kubectl" {
			continue
		}
		icMounts, _ := icm["volumeMounts"].([]any)
		for _, m := range icMounts {
			mm, _ := m.(map[string]any)
			if n, _ := mm["name"].(string); n == "toolchain" {
				found = true
			}
		}
	}
	if !found {
		t.Error("install-kubectl's read-only /toolchain mount must survive: init containers are not replaced by envbuilder, and stripping it breaks kubectl delivery")
	}
}

// TestOverlayDevcontainerWorkerStripsSecretVolumeWithoutFlag closes the gap the
// review found: the kubelet mounts secret/configMap/projected/downwardAPI volumes
// read-only regardless of volumeMount.readOnly, exactly as it does ImageVolumes.
// A read-only Secret volume is what crash-looped every devcontainer repo in
// #1187, so a Secret mount declared without readOnly:true must still be stripped
// — trusting the flag for these types would re-open that bug.
func TestOverlayDevcontainerWorkerStripsSecretVolumeWithoutFlag(t *testing.T) {
	for _, src := range []string{"secret", "configMap", "projected", "downwardAPI"} {
		t.Run(src, func(t *testing.T) {
			template := PodSpec{
				"containers": []any{
					map[string]any{
						"name": "worker", "image": "img",
						"env": []any{map[string]any{"name": "HOME", "value": "/data/home"}},
						"volumeMounts": []any{
							// No readOnly field, but the volume type forces read-only.
							map[string]any{"name": "forced", "mountPath": "/forced"},
							map[string]any{"name": "data", "mountPath": "/data"},
						},
					},
				},
				"volumes": []any{
					map[string]any{"name": "forced", src: map[string]any{}},
					map[string]any{"name": "data", "emptyDir": map[string]any{}},
				},
			}
			out := overlayDevcontainerWorker(context.Background(), template, "/bin/agentloop",
				"ghcr.io/coder/envbuilder:1.3.0", "", "", "", "", agent.Issue{Number: 11},
				agent.StartSpec{Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e"}, nil)

			containers, _ := out["containers"].([]any)
			c0, _ := containers[0].(map[string]any)
			mounts, _ := c0["volumeMounts"].([]any)
			for _, m := range mounts {
				mm, _ := m.(map[string]any)
				if n, _ := mm["name"].(string); n == "forced" {
					t.Fatalf("%s volume is always mounted read-only by the kubelet; its mount must be stripped even without readOnly:true (#1187 was a Secret volume)", src)
				}
			}
			if len(mounts) != 1 {
				t.Errorf("want only the writable data mount to survive, got %d", len(mounts))
			}
		})
	}
}

// TestOverlayWorkerCommandKeepsReadOnlyMounts pins the "devcontainer mode only"
// guarantee the review found unpinned: a NON-devcontainer worker must keep every
// mount, including read-only ones. If the strip ever leaked into the normal path
// it would silently remove the toolchain from every ordinary worker.
func TestOverlayWorkerCommandKeepsReadOnlyMounts(t *testing.T) {
	template := PodSpec{
		"containers": []any{
			map[string]any{
				"name": "worker", "image": "img",
				"env": []any{map[string]any{"name": "HOME", "value": "/data/home"}},
				"volumeMounts": []any{
					map[string]any{"name": "toolchain", "mountPath": "/toolchain", "readOnly": true},
					map[string]any{"name": "data", "mountPath": "/data"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "toolchain", "image": map[string]any{"reference": "reg/t@sha256:abc"}},
			map[string]any{"name": "data", "emptyDir": map[string]any{}},
		},
	}
	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", "", agent.Issue{Number: 12},
		agent.StartSpec{Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e"}, nil)

	containers, _ := out["containers"].([]any)
	c0, _ := containers[0].(map[string]any)
	mounts, _ := c0["volumeMounts"].([]any)
	if len(mounts) != 2 {
		t.Fatalf("a non-devcontainer worker must keep all mounts, got %d", len(mounts))
	}
}
