package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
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
	out := overlayWorkerCommand(template, "/usr/local/bin/agentloop", "", "/data/agentloop/acme/issues/42.meta/run-1/acpx-config", issue, spec)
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
	out := overlayWorkerCommand(template, "/bin/agentloop", "ghcr.io/acme/repo-dev:latest", "",
		agent.Issue{Number: 7}, agent.StartSpec{
			Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
		})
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

func TestOverlayWorkerCommandDeepCopies(t *testing.T) {
	template := PodSpec{
		"containers": []any{map[string]any{"name": "a"}},
	}
	out := overlayWorkerCommand(template, "/bin/agentloop", "", "", agent.Issue{Number: 1}, agent.StartSpec{
		Session: "s", CloneDir: "/c", PromptPath: "/p", OutputPath: "/o", StderrPath: "/e",
	})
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
		t.Errorf("labels missing or wrong: %v", labels)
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
