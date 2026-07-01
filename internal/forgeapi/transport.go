package forgeapi

import (
	"net/http"
	"time"
)

// Transport is an http.RoundTripper that records every forge call through
// the wrapped Next round-tripper to Observer. It is the single instrumentation
// point all forge HTTP clients funnel through (forge library + go-github + the
// direct REST calls in internal/tracker).
//
// A nil Observer is treated as the no-op observer so a misconfigured caller
// does not panic — the call still goes through Next.
type Transport struct {
	Next     http.RoundTripper
	Observer Observer

	// DefaultLoop labels calls whose context has no LoopFromContext value. The
	// daemon sets this to the loop name when it builds the per-loop Tracker so
	// every call from that loop is attributed even when the caller forgot to
	// thread WithLoop into the request context.
	DefaultLoop string

	// DefaultRepo is the same fallback for the repo label.
	DefaultRepo string

	// Now is the clock; tests override it to make duration deterministic.
	Now func() time.Time
}

// RoundTrip implements http.RoundTripper. It records the call to Observer
// after Next returns, regardless of success or failure: a network error is
// reported with StatusCode=0 so a hung endpoint shows up as "many calls, no
// status" instead of disappearing.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.Next
	if next == nil {
		next = http.DefaultTransport
	}
	now := t.Now
	if now == nil {
		now = time.Now
	}

	start := now()
	resp, err := next.RoundTrip(req)
	elapsed := now().Sub(start)

	if t.Observer == nil {
		return resp, err
	}

	loop := LoopFromContext(req.Context())
	if loop == "" {
		loop = t.DefaultLoop
	}
	repo, ok := SplitRepo(req.URL.Path)
	if !ok {
		repo = t.DefaultRepo
	}
	op := OpFromContext(req.Context())
	if op == "" {
		op = callerOp()
	}

	ev := CallEvent{
		Method:   req.Method,
		Route:    NormalizeRoute(req.URL.Path),
		Repo:     repo,
		Loop:     loop,
		Op:       op,
		Duration: elapsed,
		BytesIn:  reqLen(req),
	}
	if resp != nil {
		ev.StatusCode = resp.StatusCode
		ev.BytesOut = resp.ContentLength
		rl := ParseRateLimit(resp.Header)
		if rl.HasBudget() {
			rl.Repo = repo
			rl.Loop = loop
			t.Observer.RecordRateLimit(rl)
		}
	}
	t.Observer.RecordCall(ev)
	return resp, err
}

func reqLen(req *http.Request) int64 {
	if req.ContentLength > 0 {
		return req.ContentLength
	}
	return 0
}
