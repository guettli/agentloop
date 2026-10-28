package webui

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgeauth"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/webui/store"
	"github.com/guettli/otelhouseview/otelstore"
)

// fakeVerifier is an injectable ForgeVerifier that returns a canned identity
// (or error) without touching the network.
type fakeVerifier struct {
	id  *forgeauth.Identity
	err error

	gotProvider, gotDomain, gotToken string
}

func (f *fakeVerifier) Verify(_ context.Context, provider, domain, token string) (*forgeauth.Identity, error) {
	f.gotProvider, f.gotDomain, f.gotToken = provider, domain, token
	if f.err != nil {
		return nil, f.err
	}
	return f.id, nil
}

// fakeForge records every mutation and serves a canned issue, standing in for a
// per-user tracker.Client so action tests touch no forge.
type fakeForge struct {
	issue      forges.Issue
	getErr     error
	setErr     error
	commentErr error
	mergeErr   error
	closeErr   error
	closePRErr error
	reopenErr  error
	createErr  error

	setLabels [][]string
	comments  []string
	merges    []mergePRCall
	closes    []int
	closePRs  []int
	reopens   []int
	creates   []createIssueCall
	gotToken  string
	// gotCredential is the log label forgeClientFor passed to the factory.
	gotCredential string
}

type createIssueCall struct {
	title  string
	body   string
	labels []string
}

type mergePRCall struct {
	number int
	method string
}

func (f *fakeForge) GetIssue(context.Context, int) (forges.Issue, error) {
	return f.issue, f.getErr
}

func (f *fakeForge) SetLabels(_ context.Context, _ int, labels []string) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.setLabels = append(f.setLabels, append([]string(nil), labels...))
	return nil
}

func (f *fakeForge) CreateComment(_ context.Context, _ int, body string) error {
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments = append(f.comments, body)
	return nil
}

func (f *fakeForge) CreateIssue(_ context.Context, title, body string, labels []string) (forges.Issue, error) {
	if f.createErr != nil {
		return forges.Issue{}, f.createErr
	}
	f.creates = append(f.creates, createIssueCall{title: title, body: body, labels: append([]string(nil), labels...)})
	return f.issue, nil
}

func (f *fakeForge) MergePR(_ context.Context, number int, method string) error {
	if f.mergeErr != nil {
		return f.mergeErr
	}
	f.merges = append(f.merges, mergePRCall{number: number, method: method})
	return nil
}

func (f *fakeForge) UpdatePRBranch(_ context.Context, _ int) error {
	return nil
}

func (f *fakeForge) CloseIssue(_ context.Context, number int) error {
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closes = append(f.closes, number)
	return nil
}

func (f *fakeForge) ClosePR(_ context.Context, number int) error {
	if f.closePRErr != nil {
		return f.closePRErr
	}
	f.closePRs = append(f.closePRs, number)
	return nil
}

func (f *fakeForge) ReopenIssue(_ context.Context, number int) error {
	if f.reopenErr != nil {
		return f.reopenErr
	}
	f.reopens = append(f.reopens, number)
	return nil
}

// activityLog records the (loop, issue) pairs the server reported via
// OnIssueActivity, so a test can assert that a successful action queued a
// prioritised wake hint.
type activityLog struct {
	mu   sync.Mutex
	hits [][2]any
}

func (a *activityLog) record(loop string, issue int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hits = append(a.hits, [2]any{loop, issue})
}

func (a *activityLog) len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.hits)
}

// activityByServer lets a test fetch the activity log for a server built by
// newActionTestServer without widening the helper's return signature.
var (
	activityMu       sync.Mutex
	activityByServer = map[*Server]*activityLog{}
	mirrorByServer   = map[*Server]*mirrorApplyLog{}
)

func activityFor(s *Server) *activityLog {
	activityMu.Lock()
	defer activityMu.Unlock()
	return activityByServer[s]
}

// mirrorApplyLog captures MirrorApplyLabels callbacks so a test can assert
// that a Web UI action wrote the fresh label set through to the forge mirror
// (issue #897). Ordered by call time.
type mirrorApplyLog struct {
	mu   sync.Mutex
	hits []mirrorApplyHit
}

type mirrorApplyHit struct {
	loop   string
	number int
	labels []string
}

func (a *mirrorApplyLog) record(loop string, number int, labels []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hits = append(a.hits, mirrorApplyHit{loop: loop, number: number, labels: append([]string(nil), labels...)})
}

func (a *mirrorApplyLog) len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.hits)
}

func (a *mirrorApplyLog) last() (mirrorApplyHit, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.hits) == 0 {
		return mirrorApplyHit{}, false
	}
	return a.hits[len(a.hits)-1], true
}

func mirrorFor(s *Server) *mirrorApplyLog {
	activityMu.Lock()
	defer activityMu.Unlock()
	return mirrorByServer[s]
}

// newActionTestServer builds a Server wired for the action endpoints: a 32-byte
// encryption key, a fake verifier and a fake forge client factory. The returned
// fakeForge captures whatever the factory hands out so a test can assert on the
// recorded mutations. The loop "demo" allows forge user "alice".
func newActionTestServer(t *testing.T) (*Server, *fakeForge, *fakeVerifier) {
	t.Helper()
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	storeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\nchat:\n  enabled: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "code.md"),
		[]byte("---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\nautoMergeLabel: automerge\n---\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := make([]byte, store.EncryptionKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	ff := &fakeForge{}
	fv := &fakeVerifier{id: &forgeauth.Identity{Login: "alice", Scopes: []string{"repo"}}}
	al := &activityLog{}
	ml := &mirrorApplyLog{}

	s, err := New(Config{
		RPID:          "localhost",
		Origins:       []string{"http://localhost"},
		Data:          NewData(storeFromDir(t, loopDir), dataDir),
		Store:         store.New(storeDir),
		OTelStore:     otelstore.NewMemoryStore(),
		TokenEncKey:   key,
		ForgeVerifier: fv,
		NewForgeClient: func(_ context.Context, _, token, credential string) (ForgeActor, error) {
			ff.gotToken, ff.gotCredential = token, credential
			return ff, nil
		},
		OnIssueActivity:   al.record,
		MirrorApplyLabels: ml.record,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	activityMu.Lock()
	activityByServer[s] = al
	mirrorByServer[s] = ml
	activityMu.Unlock()
	return s, ff, fv
}

// connectForge stores a forge identity for user with the given login, encrypted
// under the server's key, so an action under that user passes authorization.
func connectForge(t *testing.T, s *Server, user, login string) {
	t.Helper()
	enc, err := store.EncryptToken(s.cfg.TokenEncKey, "agl_user_pat")
	if err != nil {
		t.Fatal(err)
	}
	fi := &store.ForgeIdentity{
		Username:       user,
		Provider:       store.ForgeProviderGitHub,
		Domain:         "example.com",
		Login:          login,
		TokenEnc:       enc,
		AddedAt:        s.now(),
		LastVerifiedAt: s.now(),
	}
	if err := s.cfg.Store.PutForgeIdentity(fi); err != nil {
		t.Fatal(err)
	}
}

// issueWithLabels is a small constructor for the fake forge's canned issue.
func issueWithLabels(number int, names ...string) forges.Issue {
	labels := make([]forges.Label, 0, len(names))
	for _, n := range names {
		labels = append(labels, forges.Label{Name: n})
	}
	return forges.Issue{Number: number, Labels: labels}
}

// seedCodePR writes the on-disk per-issue meta the loop populates when it
// discovers a code PR, so a handler that reads code-pr-number sees the PR
// without a live loop tick.
func seedCodePR(t *testing.T, s *Server, loopName string, issueNum, prNumber int) {
	t.Helper()
	metaDir := filepath.Join(s.cfg.Data.DataDir, loopName, "issues",
		strconv.Itoa(issueNum)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir).Set("code-pr-number", strconv.Itoa(prNumber)); err != nil {
		t.Fatal(err)
	}
}

// seedPlanPR writes the plan-pr-number meta as if the loop discovered a plan
// PR, so a handler that reads plan-pr-number sees it without a live loop tick.
func seedPlanPR(t *testing.T, s *Server, loopName string, issueNum, prNumber int) {
	t.Helper()
	metaDir := filepath.Join(s.cfg.Data.DataDir, loopName, "issues",
		strconv.Itoa(issueNum)+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := meta.New(metaDir).Set("plan-pr-number", strconv.Itoa(prNumber)); err != nil {
		t.Fatal(err)
	}
}
