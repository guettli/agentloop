package forgeapi

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

type recordObserver struct {
	mu    sync.Mutex
	calls []CallEvent
	rls   []RateLimitEvent
	cache map[string]map[string]int
}

func (r *recordObserver) RecordCall(c CallEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, c)
}

func (r *recordObserver) RecordRateLimit(e RateLimitEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rls = append(r.rls, e)
}

func (r *recordObserver) RecordCache(name, result string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = map[string]map[string]int{}
	}
	if r.cache[name] == nil {
		r.cache[name] = map[string]int{}
	}
	r.cache[name][result]++
}

type stubRT struct {
	resp *http.Response
	err  error
}

func (s *stubRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.resp != nil {
		s.resp.Request = req
	}
	return s.resp, s.err
}

func TestTransportRecordsCallWithLoopAndRoute(t *testing.T) {
	obs := &recordObserver{}
	header := http.Header{}
	header.Set("X-RateLimit-Limit", "5000")
	header.Set("X-RateLimit-Remaining", "4500")
	header.Set("X-RateLimit-Used", "500")

	tr := &Transport{
		Next: &stubRT{resp: &http.Response{
			StatusCode:    http.StatusOK,
			Header:        header,
			Body:          io.NopCloser(bytes.NewReader([]byte("{}"))),
			ContentLength: 2,
		}},
		Observer:    obs,
		DefaultLoop: "agentloop",
	}

	req, _ := http.NewRequest(http.MethodGet,
		"https://api.github.com/repos/foo/bar/issues/42?per_page=1", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil || resp == nil {
		t.Fatalf("RoundTrip: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	if len(obs.calls) != 1 {
		t.Fatalf("want 1 call recorded, got %d", len(obs.calls))
	}
	c := obs.calls[0]
	if c.Method != http.MethodGet {
		t.Errorf("method: %q", c.Method)
	}
	if c.Route != "/repos/{owner}/{repo}/issues/{n}" {
		t.Errorf("route: %q", c.Route)
	}
	if c.Repo != "foo/bar" {
		t.Errorf("repo: %q", c.Repo)
	}
	if c.Loop != "agentloop" {
		t.Errorf("loop: %q", c.Loop)
	}
	if c.StatusCode != http.StatusOK {
		t.Errorf("status: %d", c.StatusCode)
	}
	if c.BytesOut != 2 {
		t.Errorf("bytesOut: %d", c.BytesOut)
	}

	if len(obs.rls) != 1 {
		t.Fatalf("want 1 ratelimit event, got %d", len(obs.rls))
	}
	rl := obs.rls[0]
	if rl.Remaining != 4500 || rl.Limit != 5000 || rl.Repo != "foo/bar" || rl.Loop != "agentloop" {
		t.Errorf("ratelimit event: %+v", rl)
	}
}

func TestTransportFallsBackToDefaultLoop(t *testing.T) {
	obs := &recordObserver{}
	tr := &Transport{
		Next:        &stubRT{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}},
		Observer:    obs,
		DefaultLoop: "webui",
		DefaultRepo: "fallback/repo",
	}
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/user", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(obs.calls) != 1 || obs.calls[0].Loop != "webui" {
		t.Errorf("calls: %+v", obs.calls)
	}
	if obs.calls[0].Repo != "fallback/repo" {
		t.Errorf("repo fallback: %q", obs.calls[0].Repo)
	}
	if obs.calls[0].Route != "/user" {
		t.Errorf("route: %q", obs.calls[0].Route)
	}
}

func TestTransportRecordsNetworkError(t *testing.T) {
	obs := &recordObserver{}
	tr := &Transport{
		Next:     &stubRT{err: io.ErrUnexpectedEOF},
		Observer: obs,
	}
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/foo/bar/pulls", nil)
	resp, err := tr.RoundTrip(req)
	if err == nil {
		t.Fatal("want error")
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	if len(obs.calls) != 1 {
		t.Fatalf("want one call recorded, got %d", len(obs.calls))
	}
	if obs.calls[0].StatusCode != 0 {
		t.Errorf("network-error call should have status 0; got %d", obs.calls[0].StatusCode)
	}
	if len(obs.rls) != 0 {
		t.Errorf("network-error call must not emit a ratelimit event; got %d", len(obs.rls))
	}
}

func TestTransportNilObserverNoPanic(t *testing.T) {
	tr := &Transport{
		Next: &stubRT{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}},
	}
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/user", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestTransportClockOverride(t *testing.T) {
	obs := &recordObserver{}
	t0 := time.Unix(1700000000, 0)
	clock := []time.Time{t0, t0.Add(150 * time.Millisecond)}
	idx := 0
	tr := &Transport{
		Next:     &stubRT{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}},
		Observer: obs,
		Now: func() time.Time {
			t := clock[idx]
			idx++
			return t
		},
	}
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/foo/bar/issues", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := obs.calls[0].Duration; got != 150*time.Millisecond {
		t.Errorf("duration: want 150ms, got %v", got)
	}
}
