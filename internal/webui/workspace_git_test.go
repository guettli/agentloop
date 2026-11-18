package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// gitForge is a TLS smart-HTTP git server (git http-backend) that demands the
// daemon's forge token, like a private repo on GitHub.
type gitForge struct {
	srv  *httptest.Server
	mu   sync.Mutex
	auth []string // Authorization headers it saw
}

func newGitForge(t *testing.T, root string) *gitForge {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	f := &gitForge{}
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if u, p, ok := r.BasicAuth(); !ok || u != "x-access-token" || p != "forge-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			http.Error(w, "auth required", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func runGit(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir, "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// cloneEnv is the env clone-repo runs git with (dispatcher.go).
func cloneEnv(token string) []string {
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + token}
}

func TestWorkspaceGitProxy(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "forge")
	bare := filepath.Join(root, "x", "y.git")
	work := filepath.Join(tmp, "work")
	for _, d := range []string{bare, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, bare, "init", "-q", "--bare")
	mustGit(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("private\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", ".")
	mustGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	mustGit(t, work, "branch", "feature/x")
	mustGit(t, work, "push", "-q", bare, "main", "feature/x")

	forge := newGitForge(t, root)
	t.Setenv("FORGE_TOKEN", "forge-secret")

	s, store := newTestServerWithConfigDB(t)
	s.cfg.TokenEncKey = make([]byte, 32)
	s.workspaceGitTransport = forge.srv.Client().Transport
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	repo.Config.RepoURL = forge.srv.URL + "/x/y.git"
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	// The clock is set before the server goroutines exist (race detector).
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	daemon := httptest.NewServer(s)
	t.Cleanup(daemon.Close)
	proxyURL := daemon.URL + workspaceGitPrefix + "demo"
	token := s.mintWorkspaceGitToken("demo", now)
	if token == "" {
		t.Fatal("no token with an encryption key")
	}

	// The workspace clones the private repo through the proxy.
	dst := filepath.Join(tmp, "clone")
	if out, err := runGit(t, tmp, cloneEnv(token), "-c", "credential.helper=", "clone", "-q", "--branch", "feature/x", "--", proxyURL, dst); err != nil {
		t.Fatalf("clone through proxy: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "README")); err != nil || string(b) != "private\n" {
		t.Fatalf("README = %q, %v", b, err)
	}
	forge.mu.Lock()
	for _, a := range forge.auth {
		if strings.Contains(a, token) || !strings.HasPrefix(a, "Basic ") {
			t.Errorf("forge saw Authorization %q, want only the daemon's basic auth", a)
		}
	}
	forge.mu.Unlock()

	// Pushing through the proxy is not possible, not even with the token.
	if out, err := runGit(t, dst, cloneEnv(token), "push", proxyURL, "HEAD:refs/heads/evil"); err == nil {
		t.Fatalf("push through proxy succeeded:\n%s", out)
	}

	refused := map[string]string{
		"no token":        "",
		"garbage":         "abc",
		"other repo":      s.mintWorkspaceGitToken("other", now),
		"tampered expiry": "9999999999." + strings.SplitN(token, ".", 2)[1],
		"expired":         s.mintWorkspaceGitToken("demo", now.Add(-2*workspaceGitTokenTTL)),
		"expires now":     s.mintWorkspaceGitToken("demo", now.Add(-workspaceGitTokenTTL)),
	}
	for name, tok := range refused {
		req := httptest.NewRequest(http.MethodGet, workspaceGitPrefix+"demo/info/refs?service=git-upload-pack", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, w.Code)
		}
	}

	// Only the two fetch requests are proxied.
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "demo/info/refs?service=git-receive-pack"},
		{http.MethodPost, "demo/git-receive-pack"},
		{http.MethodGet, "demo/HEAD"},
		{http.MethodGet, "demo/info/refs"},
	} {
		req := httptest.NewRequest(c.method, workspaceGitPrefix+c.path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, w.Code)
		}
	}

	// Unknown repo with a valid token for it: 404, not a proxy to nowhere.
	req := httptest.NewRequest(http.MethodGet, workspaceGitPrefix+"nope/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer "+s.mintWorkspaceGitToken("nope", now))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown repo: %d, want 404", w.Code)
	}

	// Without an encryption key there is no proxy at all.
	s.cfg.TokenEncKey = nil
	if tok := s.mintWorkspaceGitToken("demo", now); tok != "" {
		t.Errorf("token without key: %q", tok)
	}
}

// A forge refusing the daemon's token must not make git ask the workspace
// for credentials: the proxy answers 502.
func TestWorkspaceGitProxyForgeRefuses(t *testing.T) {
	root := t.TempDir()
	forge := newGitForge(t, root)
	t.Setenv("FORGE_TOKEN", "wrong")
	s, store := newTestServerWithConfigDB(t)
	s.cfg.TokenEncKey = make([]byte, 32)
	s.workspaceGitTransport = forge.srv.Client().Transport
	repo, _ := store.LoadOne(context.Background(), "demo")
	repo.Config.RepoURL = forge.srv.URL + "/x/y.git"
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, workspaceGitPrefix+"demo/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer "+s.mintWorkspaceGitToken("demo", s.now()))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("forge 401: %d %v, want 502 without a challenge", w.Code, w.Header())
	}
}

// The clone-repo command of the workspace template (the golden file the k8s
// package checks), run for real: through the proxy, with a hostile branch,
// and falling back to the direct clone when the proxy refuses.
func TestWorkspaceCloneCommand(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "forge")
	bare := filepath.Join(root, "x", "y.git")
	work := filepath.Join(tmp, "work")
	for _, d := range []string{bare, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, bare, "init", "-q", "--bare")
	mustGit(t, work, "init", "-q", "-b", "main")
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(work, "f"), []byte(strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, work, "add", ".")
		mustGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "c")
	}
	mustGit(t, work, "push", "-q", bare, "main")
	forge := newGitForge(t, root)
	t.Setenv("FORGE_TOKEN", "forge-secret")
	s, store := newTestServerWithConfigDB(t)
	s.cfg.TokenEncKey = make([]byte, 32)
	s.workspaceGitTransport = forge.srv.Client().Transport
	repo, err := store.LoadOne(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	forgeURL := forge.srv.URL + "/x/y.git"
	repo.Config.RepoURL = forgeURL
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Content-Encoding")+"|"+r.Header.Get("Git-Protocol"))
		mu.Unlock()
		s.ServeHTTP(w, r)
	}))
	t.Cleanup(daemon.Close)
	proxyURL := daemon.URL + workspaceGitPrefix + "demo"

	golden, err := os.ReadFile("../k8s/testdata/workspace-template/devcontainer-grpc.json")
	if err != nil {
		t.Fatal(err)
	}
	var tpl struct {
		Spec struct {
			PodTemplate struct {
				Spec struct {
					InitContainers []struct {
						Name    string   `json:"name"`
						Command []string `json:"command"`
					} `json:"initContainers"`
				} `json:"spec"`
			} `json:"podTemplate"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(golden, &tpl); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, c := range tpl.Spec.PodTemplate.Spec.InitContainers {
		if c.Name == "clone-repo" {
			script = c.Command[len(c.Command)-1]
		}
	}
	if script == "" {
		t.Fatal("no clone-repo in the golden template")
	}
	// The golden clones the fixture forge into /data/workspace.
	dst := filepath.Join(tmp, "clone")
	script = strings.ReplaceAll(script, "/data/workspace", dst)
	script = strings.ReplaceAll(script, "'https://forge.example/acme/acme.git'", "'"+forgeURL+"'")
	run := func(env ...string) (string, error) {
		c := exec.Command("sh", "-c", script)
		c.Env = append(os.Environ(), "HOME="+tmp, "GIT_CONFIG_NOSYSTEM=1", "GIT_SSL_NO_VERIFY=1")
		c.Env = append(c.Env, env...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	token := s.mintWorkspaceGitToken("demo", s.now())

	pwned := filepath.Join(tmp, "pwned")
	if _, err := run("AGENTLOOP_WORKSPACE_BRANCH=main$(touch "+pwned+")", "AGENTLOOP_WORKSPACE_GIT_URL="+proxyURL, "AGENTLOOP_WORKSPACE_GIT_TOKEN="+token); err == nil {
		t.Error("clone of a hostile branch name succeeded")
	}
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("branch name injected a command")
	}

	// Through the proxy: origin points at the forge again, the token is
	// nowhere in the checkout's config.
	if out, err := run("AGENTLOOP_WORKSPACE_GIT_URL="+proxyURL, "AGENTLOOP_WORKSPACE_GIT_TOKEN="+token); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if out, _ := runGit(t, dst, nil, "rev-parse", "--abbrev-ref", "@{upstream}"); strings.TrimSpace(out) != "origin/main" {
		t.Errorf("upstream = %q", out)
	}
	cfg, _ := runGit(t, dst, nil, "config", "--list", "--local")
	if !strings.Contains(cfg, "remote.origin.url="+forgeURL) || strings.Contains(cfg, token) || strings.Contains(cfg, "workspace-git") {
		t.Errorf("checkout config:\n%s", cfg)
	}

	// A later Pod of the workspace (#1551), its token long expired, keeps
	// the checkout on the PVC, unpushed work included, instead of cloning.
	if err := os.WriteFile(filepath.Join(dst, "unpushed"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := s.mintWorkspaceGitToken("demo", s.now().Add(-2*workspaceGitTokenTTL))
	if out, err := run("AGENTLOOP_WORKSPACE_GIT_URL="+proxyURL, "AGENTLOOP_WORKSPACE_GIT_TOKEN="+old); err != nil || !strings.Contains(out, "keeping the existing checkout") {
		t.Fatalf("second Pod: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dst, "unpushed")); err != nil {
		t.Fatalf("unpushed work gone: %v", err)
	}

	// A fetch with much local history sends gzip bodies; protocol v2 and v0
	// both pass the proxy.
	for i := range 300 {
		if err := os.WriteFile(filepath.Join(dst, "g"), []byte(strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dst, "add", ".")
		mustGit(t, dst, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "l")
	}
	if err := os.WriteFile(filepath.Join(work, "h"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", ".")
	mustGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "r")
	mustGit(t, work, "push", "-q", bare, "main")
	mu.Lock()
	seen = nil
	mu.Unlock()
	for _, proto := range []string{"2", "0"} {
		if out, err := runGit(t, dst, cloneEnv(token), "-c", "protocol.version="+proto, "-c", "credential.helper=", "fetch", "-q", proxyURL, "main"); err != nil {
			t.Fatalf("fetch v%s: %v\n%s", proto, err, out)
		}
	}
	mu.Lock()
	joined := strings.Join(seen, " ")
	mu.Unlock()
	if !strings.Contains(joined, "gzip|") || !strings.Contains(joined, "version=2") {
		t.Errorf("requests %v: want a gzip body and a protocol v2 request", seen)
	}

	// An expired token: the proxy refuses, the command falls back to the
	// direct clone (which here has no forge credential, like a workspace)
	// and fails cleanly instead of prompting.
	if err := os.RemoveAll(dst); err != nil {
		t.Fatal(err)
	}
	expired := s.mintWorkspaceGitToken("demo", s.now().Add(-2*workspaceGitTokenTTL))
	out, err := run("AGENTLOOP_WORKSPACE_GIT_URL="+proxyURL, "AGENTLOOP_WORKSPACE_GIT_TOKEN="+expired, "GIT_TERMINAL_PROMPT=0", "FORGE_TOKEN=")
	if err == nil {
		t.Fatalf("clone with an expired token succeeded:\n%s", out)
	}
	mu.Lock()
	n := len(seen)
	mu.Unlock()
	if n == 0 {
		t.Error("the proxy was not tried first")
	}
	forge.mu.Lock()
	last := forge.auth[len(forge.auth)-1]
	forge.mu.Unlock()
	if last != "" {
		t.Errorf("the direct fallback sent %q to the forge, want no credential", last)
	}
}

// A forge redirect is not passed on to the workspace.
func TestWorkspaceGitProxyRedirect(t *testing.T) {
	forge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/x", http.StatusMovedPermanently)
	}))
	t.Cleanup(forge.Close)
	s, store := newTestServerWithConfigDB(t)
	s.cfg.TokenEncKey = make([]byte, 32)
	s.workspaceGitTransport = forge.Client().Transport
	repo, _ := store.LoadOne(context.Background(), "demo")
	repo.Config.RepoURL = forge.URL + "/x/y.git"
	if err := store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, workspaceGitPrefix+"demo/info/refs?service=git-upload-pack&service=git-receive-pack", nil)
	req.Header.Set("Authorization", "Bearer "+s.mintWorkspaceGitToken("demo", s.now()))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" {
		t.Errorf("forge redirect: %d %v, want 502 without Location", w.Code, w.Header())
	}
}
