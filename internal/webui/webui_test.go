package webui

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHealthz(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(t.TempDir()).ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("healthz = %d %q", rec.Code, rec.Body.String())
	}
}

func TestStatusEmptyDir(t *testing.T) {
	st := getStatus(t, filepath.Join(t.TempDir(), "does-not-exist"))
	if len(st.Repos) != 0 {
		t.Fatalf("want no repos, got %+v", st.Repos)
	}
}

func TestStatusReportsIssuesMetaAndRuns(t *testing.T) {
	dir := t.TempDir()
	// dir/agentloop/issues/{49 clone, 49.meta/{lock, run-0001/}}
	issues := filepath.Join(dir, "agentloop", "issues")
	mustMkdir(t, filepath.Join(issues, "49"))                  // clone
	mustMkdir(t, filepath.Join(issues, "49.meta", "run-0001")) // a run
	mustWrite(t, filepath.Join(issues, "49.meta", "agent.lock"), "pid 1234\n")
	mustMkdir(t, filepath.Join(issues, "7.meta")) // meta only, no clone

	st := getStatus(t, dir)
	if len(st.Repos) != 1 || st.Repos[0].Name != "agentloop" {
		t.Fatalf("repos = %+v", st.Repos)
	}
	issuesOut := st.Repos[0].Issues
	if len(issuesOut) != 2 {
		t.Fatalf("want 2 issues, got %+v", issuesOut)
	}
	// Sorted: "49" then "7" is string order -> "49","7".
	by := map[string]Issue{}
	for _, i := range issuesOut {
		by[i.Number] = i
	}
	i49 := by["49"]
	if !i49.HasClone {
		t.Fatalf("issue 49 should have a clone")
	}
	if i49.Meta["agent.lock"] != "pid 1234" {
		t.Fatalf("meta = %v", i49.Meta)
	}
	if len(i49.Runs) != 1 || i49.Runs[0] != "run-0001" {
		t.Fatalf("runs = %v", i49.Runs)
	}
	if by["7"].HasClone {
		t.Fatalf("issue 7 should have no clone")
	}
}

func getStatus(t *testing.T, dataDir string) Status {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler(dataDir).ServeHTTP(rec, httptest.NewRequest("GET", "/api/status", nil))
	if rec.Code != 200 {
		t.Fatalf("status code %d: %s", rec.Code, rec.Body.String())
	}
	var st Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return st
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
