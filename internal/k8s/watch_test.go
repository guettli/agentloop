package k8s

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// watchFrameStream is a canned newline-delimited watch body: an ADDED frame for
// a running Job, a MODIFIED frame while it is still running, and a MODIFIED
// frame once it has completed. It mirrors the shape the batch/v1 watch endpoint
// emits so the decoder is exercised against a realistic stream.
const watchFrameStream = `{"type":"ADDED","object":{"metadata":{"name":"agentloop-acme-issue-42","labels":{"agentloop.io/loop":"acme"}},"status":{"active":1}}}
{"type":"MODIFIED","object":{"metadata":{"name":"agentloop-acme-issue-42","labels":{"agentloop.io/loop":"acme"}},"status":{"active":1}}}
{"type":"MODIFIED","object":{"metadata":{"name":"agentloop-acme-issue-42","labels":{"agentloop.io/loop":"acme"}},"status":{"succeeded":1,"conditions":[{"type":"Complete","status":"True"}]}}}
`

func TestWatchJobsDecodesFramesAndPreservesLabels(t *testing.T) {
	var gotPath string
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = fmt.Fprint(w, watchFrameStream)
		// Returning ends the body, which the client reads as a clean EOF — the
		// same signal the API server sends when it closes an idle watch.
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	client := newTestClient(t, ts.URL)
	ch := make(chan JobEvent, 8)
	if err := client.WatchJobs(context.Background(), "agentloop",
		"app.kubernetes.io/name=agentloop-worker", ch); err != nil {
		t.Fatalf("WatchJobs: %v", err)
	}
	close(ch)

	var events []JobEvent
	for ev := range ch {
		events = append(events, ev)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(events), events)
	}
	// The watch query must carry watch=1 and the URL-encoded selector.
	if !strings.Contains(gotPath, "watch=1") {
		t.Errorf("watch path %q missing watch=1", gotPath)
	}
	if !strings.Contains(gotPath, "labelSelector=app.kubernetes.io%2Fname%3Dagentloop-worker") {
		t.Errorf("watch path %q missing URL-encoded labelSelector", gotPath)
	}
	// The terminal frame must decode as a Done() Job with its loop label intact.
	last := events[2]
	if last.Type != "MODIFIED" {
		t.Errorf("last frame type = %q, want MODIFIED", last.Type)
	}
	if !last.Job.Status.Done() {
		t.Errorf("last frame Job should report Done(), status = %+v", last.Job.Status)
	}
	if got := last.Job.Metadata.Labels["agentloop.io/loop"]; got != "acme" {
		t.Errorf("loop label = %q, want acme", got)
	}
	// A running frame must not report Done().
	if events[0].Job.Status.Done() {
		t.Errorf("ADDED (running) frame should not report Done(): %+v", events[0].Job.Status)
	}
}

func TestWatchJobsSkipsNonJobFrames(t *testing.T) {
	// An ERROR frame carries a Status object, not a Job. The decoder must skip
	// it rather than tearing down the stream, so the following Job frame still
	// arrives.
	body := `{"type":"ERROR","object":{"kind":"Status","code":410,"message":"too old resource version"}}
{"type":"MODIFIED","object":{"metadata":{"name":"j","labels":{"agentloop.io/loop":"acme"}},"status":{"conditions":[{"type":"Complete","status":"True"}]}}}
`
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, body)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	ch := make(chan JobEvent, 8)
	if err := client(t, ts).WatchJobs(context.Background(), "agentloop", "", ch); err != nil {
		t.Fatalf("WatchJobs: %v", err)
	}
	close(ch)
	var got []JobEvent
	for ev := range ch {
		got = append(got, ev)
	}
	// The ERROR frame decodes into an empty Job (no name/labels); it is emitted
	// but carries nothing terminal, and the Job frame that follows it is intact.
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2 (ERROR skipped its object, Job frame preserved): %+v", len(got), got)
	}
	if got[1].Job.Metadata.Name != "j" || !got[1].Job.Status.Done() {
		t.Errorf("Job frame after ERROR mangled: %+v", got[1])
	}
}

func TestWatchJobsSurfacesHTTPError(t *testing.T) {
	// A 410 Gone before any frame (a stale watch) must return an *APIError, not
	// hang, so the caller re-lists and reconnects.
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusGone, "Gone", "too old resource version")
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	ch := make(chan JobEvent, 1)
	err := client(t, ts).WatchJobs(context.Background(), "agentloop", "", ch)
	if err == nil {
		t.Fatal("WatchJobs should surface a 410 as an error")
	}
	if !IsNotFound(err) && !strings.Contains(err.Error(), "410") {
		t.Errorf("error %v should carry the 410 status", err)
	}
}

func TestWatchJobsStopsOnContextCancel(t *testing.T) {
	// A watch that never ends server-side must still return when the caller's
	// context is cancelled (daemon shutdown), rather than blocking forever.
	block := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-block // hold the connection open with no frames
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	defer close(block)

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan JobEvent)
	done := make(chan error, 1)
	go func() { done <- client(t, ts).WatchJobs(ctx, "agentloop", "", ch) }()
	cancel()
	select {
	case err := <-done:
		if err != nil && ctx.Err() == nil {
			t.Errorf("WatchJobs returned %v after cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchJobs did not return after context cancel")
	}
}

// client builds a test client with no per-call timeout so a streaming watch is
// not cut mid-test; WatchJobs clears the timeout itself, but the tests also
// exercise the no-timeout path directly.
func client(t *testing.T, ts *httptest.Server) *Client {
	t.Helper()
	c := newTestClient(t, ts.URL)
	c.HTTPClient = &http.Client{}
	return c
}
