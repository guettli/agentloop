package tracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgeapi"
)

// fakeObserver collects events emitted by the wired-up RoundTripper so the
// tests assert on what the observer actually sees rather than scraping the
// rendered metrics text.
type fakeObserver struct {
	calls  atomic.Int64
	rls    atomic.Int64
	caches map[string]map[string]int
}

func newFakeObserver() *fakeObserver {
	return &fakeObserver{caches: map[string]map[string]int{}}
}

func (f *fakeObserver) RecordCall(forgeapi.CallEvent)           { f.calls.Add(1) }
func (f *fakeObserver) RecordRateLimit(forgeapi.RateLimitEvent) { f.rls.Add(1) }
func (f *fakeObserver) RecordCache(cache, result string) {
	if f.caches[cache] == nil {
		f.caches[cache] = map[string]int{}
	}
	f.caches[cache][result]++
}

// TestClientHTTPClientInstrumented covers the wire-up: a direct REST call
// (githubRepoPush in access.go) is routed through the instrumented http.Client
// installed by newWithToken's instrumentedHTTPClient, so the observer sees it
// with the loop and repo labels baked in by WithLoopName / WithObserver.
func TestClientHTTPClientInstrumented(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Used", "1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"permissions": {"push": true}}`))
	}))
	defer srv.Close()

	obs := newFakeObserver()
	cli := &Client{
		owner:      "foo",
		repo:       "bar",
		token:      "t",
		forgeType:  forges.GitHub,
		apiBase:    srv.URL,
		httpClient: instrumentedHTTPClient(obs, "agentloop", "foo/bar"),
	}
	if err := cli.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("CheckRepoWriteAccess: %v", err)
	}
	if obs.calls.Load() != 1 {
		t.Errorf("want 1 recorded call, got %d", obs.calls.Load())
	}
	if obs.rls.Load() != 1 {
		t.Errorf("want 1 ratelimit event, got %d", obs.rls.Load())
	}
}

// TestCachedClientReportsCacheHitMiss verifies the cache instrumentation
// across ListOpenPRs (first call missed, two more served from cache).
func TestCachedClientReportsCacheHitMiss(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	obs := newFakeObserver()
	c.observer = obs

	under.openPRs = []PR{{Number: 1}, {Number: 2}}
	for i := 0; i < 3; i++ {
		if _, err := c.ListOpenPRs(context.Background()); err != nil {
			t.Fatalf("ListOpenPRs iter %d: %v", i, err)
		}
	}
	got := obs.caches["list_open_prs"]
	if got["miss"] != 1 || got["hit"] != 2 {
		t.Errorf("ListOpenPRs cache: want miss=1 hit=2; got %+v", got)
	}

	for i := 0; i < 2; i++ {
		if _, err := c.ListWorkflowRuns(context.Background()); err != nil {
			t.Fatalf("ListWorkflowRuns iter %d: %v", i, err)
		}
	}
	gotWF := obs.caches["list_workflow_runs"]
	if gotWF["miss"] != 1 || gotWF["hit"] != 1 {
		t.Errorf("ListWorkflowRuns cache: want miss=1 hit=1; got %+v", gotWF)
	}
}

// TestCachedClientEnsureLabelCacheCounted asserts the ensure_label cache
// records hit/miss; combined with the existing label-ensure backstop test
// this proves we won't lose visibility on the storm that motivated #422.
func TestCachedClientEnsureLabelCacheCounted(t *testing.T) {
	c, _, _ := cachedTestClient(t)
	obs := newFakeObserver()
	c.observer = obs
	for i := 0; i < 3; i++ {
		if err := c.EnsureLabel(context.Background(), "loop/code", "desc"); err != nil {
			t.Fatalf("EnsureLabel iter %d: %v", i, err)
		}
	}
	got := obs.caches["ensure_label"]
	if got["miss"] != 1 || got["hit"] != 2 {
		t.Errorf("ensure_label cache: want miss=1 hit=2; got %+v", got)
	}
}
