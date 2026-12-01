package k8s

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/runstore"
)

// fakeReviewAPI answers TokenReviews with status and serves one Pod.
func fakeReviewAPI(t *testing.T, status tokenReviewStatus, pod Pod) (*Client, *tokenReview) {
	t.Helper()
	var got tokenReview
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/authentication.k8s.io/v1/tokenreviews", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := got
		resp.Status = status
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods/", func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/agentloop/pods/") != pod.Metadata.Name {
			http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(pod)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return newTestClient(t, ts.URL), &got
}

func validReview() tokenReviewStatus {
	var s tokenReviewStatus
	s.Authenticated = true
	s.Audiences = []string{RunStoreAudience}
	s.User.Username = "system:serviceaccount:agentloop:agentloop-worker"
	s.User.Extra = map[string][]string{
		podNameExtra: {"agentloop-demo-issue-7-run-x"},
		podUIDExtra:  {"uid-1"},
	}
	return s
}

func workerPod() Pod {
	return Pod{Metadata: ObjectMeta{
		Name: "agentloop-demo-issue-7-run-x",
		UID:  "uid-1",
		Labels: map[string]string{
			workerNameLabel:  workerNameValue,
			managedByLabel:   managedByValue,
			workerLoopLabel:  "demo",
			workerIssueLabel: "7",
		},
		Annotations: map[string]string{
			workerRunAnnotation:     "20261121T000000Z",
			workerSessionAnnotation: "agentloop-demo-issue-7-code",
			workerRepoAnnotation:    "https://github.com/o/demo",
		},
	}}
}

func TestReviewWorkerToken(t *testing.T) {
	c, sent := fakeReviewAPI(t, validReview(), workerPod())
	run, err := c.ReviewWorkerToken(context.Background(), "tok")
	if err != nil {
		t.Fatalf("ReviewWorkerToken: %v", err)
	}
	if run != (WorkerRun{Pod: "agentloop-demo-issue-7-run-x", Loop: "demo", Issue: 7, RunTS: "20261121T000000Z", Session: "agentloop-demo-issue-7-code", RepoURL: "https://github.com/o/demo"}) {
		t.Errorf("run = %+v", run)
	}
	if sent.Spec.Token != "tok" || len(sent.Spec.Audiences) != 1 || sent.Spec.Audiences[0] != RunStoreAudience {
		t.Errorf("review spec = %+v, want the token and audience %q", sent.Spec, RunStoreAudience)
	}
}

// TestReviewWorkerTokenRejects covers each condition ReviewWorkerToken
// requires; any one failing must reject the token.
func TestReviewWorkerTokenRejects(t *testing.T) {
	cases := map[string]struct {
		status func(*tokenReviewStatus)
		pod    func(*Pod)
		want   string
	}{
		"not authenticated":   {status: func(s *tokenReviewStatus) { s.Authenticated = false; s.Error = "expired" }, want: "not authenticated"},
		"wrong audience":      {status: func(s *tokenReviewStatus) { s.Audiences = []string{"https://kubernetes.default.svc"} }, want: "audiences"},
		"other namespace":     {status: func(s *tokenReviewStatus) { s.User.Username = "system:serviceaccount:other:agentloop-worker" }, want: "namespace"},
		"not an SA":           {status: func(s *tokenReviewStatus) { s.User.Username = "alice" }, want: "namespace"},
		"not pod bound":       {status: func(s *tokenReviewStatus) { s.User.Extra = nil }, want: "not bound to a Pod"},
		"pod gone":            {status: func(s *tokenReviewStatus) { s.User.Extra[podNameExtra] = []string{"gone"} }, want: "get Pod"},
		"pod replaced":        {pod: func(p *Pod) { p.Metadata.UID = "uid-2" }, want: "UID"},
		"not a worker":        {pod: func(p *Pod) { p.Metadata.Labels[workerNameLabel] = "agentloop-prebuild" }, want: "not an agentloop worker"},
		"no loop label":       {pod: func(p *Pod) { delete(p.Metadata.Labels, workerLoopLabel) }, want: workerLoopLabel},
		"bad issue label":     {pod: func(p *Pod) { p.Metadata.Labels[workerIssueLabel] = "x" }, want: workerIssueLabel},
		"zero issue label":    {pod: func(p *Pod) { p.Metadata.Labels[workerIssueLabel] = "0" }, want: workerIssueLabel},
		"pod succeeded":       {pod: func(p *Pod) { p.Status.Phase = "Succeeded" }, want: "finished"},
		"pod failed":          {pod: func(p *Pod) { p.Status.Phase = "Failed" }, want: "finished"},
		"run without session": {pod: func(p *Pod) { delete(p.Metadata.Annotations, workerSessionAnnotation) }, want: `has run "20261121T000000Z" session ""`},
		"session without run": {pod: func(p *Pod) { delete(p.Metadata.Annotations, workerRunAnnotation) }, want: `has run "" session "agentloop-demo-issue-7-code"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			st, pod := validReview(), workerPod()
			if tc.status != nil {
				tc.status(&st)
			}
			if tc.pod != nil {
				tc.pod(&pod)
			}
			c, _ := fakeReviewAPI(t, st, pod)
			_, err := c.ReviewWorkerToken(context.Background(), "tok")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.want)
			}
			if !runstore.IsRejected(err) {
				t.Errorf("err = %v is not a rejection; callers would retry a dead token", err)
			}
		})
	}
}

// TestReviewWorkerTokenApiserverFailure: when the apiserver fails, there is
// no verdict, so the error must not be a rejection; the RunStore and the
// model proxy then answer "retry" instead of "invalid token" (#1591).
func TestReviewWorkerTokenApiserverFailure(t *testing.T) {
	cases := map[string]struct{ review, pod int }{
		"token review 500": {review: http.StatusInternalServerError},
		"pod get 503":      {pod: http.StatusServiceUnavailable},
		"pod get 429":      {pod: http.StatusTooManyRequests},
		// The daemon's own RBAC is refused: no verdict on the worker's token
		// (it is logged at ERROR instead).
		"pod get 403": {pod: http.StatusForbidden},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/apis/authentication.k8s.io/v1/tokenreviews", func(w http.ResponseWriter, r *http.Request) {
				if tc.review != 0 {
					http.Error(w, `{"kind":"Status"}`, tc.review)
					return
				}
				var rv tokenReview
				_ = json.NewDecoder(r.Body).Decode(&rv)
				rv.Status = validReview()
				_ = json.NewEncoder(w).Encode(rv)
			})
			mux.HandleFunc("/api/v1/namespaces/agentloop/pods/", func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, `{"kind":"Status"}`, tc.pod)
			})
			ts := httptest.NewServer(mux)
			t.Cleanup(ts.Close)
			_, err := newTestClient(t, ts.URL).ReviewWorkerToken(context.Background(), "tok")
			if err == nil || runstore.IsRejected(err) {
				t.Fatalf("err = %v, want a non-rejection error", err)
			}
		})
	}
}

// TestReviewWorkerTokenTransportFailure: an unreachable apiserver is no
// verdict either.
func TestReviewWorkerTokenTransportFailure(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	url := ts.URL
	ts.Close()
	_, err := newTestClient(t, url).ReviewWorkerToken(context.Background(), "tok")
	if err == nil || runstore.IsRejected(err) {
		t.Fatalf("err = %v, want a non-rejection error", err)
	}
}

// TestReviewWorkerTokenAcceptsTerminatingPod: after SIGTERM a worker still
// saves its session snapshot and credential during the grace period, so a
// Pod being deleted but still running must pass.
func TestReviewWorkerTokenAcceptsTerminatingPod(t *testing.T) {
	pod := workerPod()
	now := time.Now()
	pod.Metadata.DeletionTimestamp = &now
	pod.Status.Phase = "Running"
	c, _ := fakeReviewAPI(t, validReview(), pod)
	if _, err := c.ReviewWorkerToken(context.Background(), "tok"); err != nil {
		t.Fatalf("terminating Pod rejected: %v", err)
	}
}

// TestReviewWorkerTokenUnboundPod: a Pod dispatched before the leader recorded
// its run is still accepted, limited to its loop and issue (empty RunTS and
// Session), so an upgrade does not cut off workers already running.
func TestReviewWorkerTokenUnboundPod(t *testing.T) {
	pod := workerPod()
	pod.Metadata.Annotations = nil
	c, _ := fakeReviewAPI(t, validReview(), pod)
	run, err := c.ReviewWorkerToken(context.Background(), "tok")
	if err != nil {
		t.Fatalf("ReviewWorkerToken: %v", err)
	}
	if run != (WorkerRun{Pod: "agentloop-demo-issue-7-run-x", Loop: "demo", Issue: 7}) {
		t.Errorf("run = %+v", run)
	}
}

func TestWorkerRunAnnotations(t *testing.T) {
	spec := agent.StartSpec{
		Session:    "agentloop-acme-issue-42-code",
		PromptPath: "/data/agentloop/acme/issues/42.meta/run-20260101T000000Z/prompt.md",
	}
	got, err := workerRunAnnotations(spec)
	if err != nil {
		t.Fatalf("workerRunAnnotations: %v", err)
	}
	if got[workerRunAnnotation] != "20260101T000000Z" || got[workerSessionAnnotation] != "agentloop-acme-issue-42-code" || len(got) != 2 {
		t.Errorf("annotations = %v", got)
	}
	if _, err := workerRunAnnotations(agent.StartSpec{PromptPath: spec.PromptPath}); err == nil {
		t.Error("no error for a run without a session")
	}
	if _, err := workerRunAnnotations(agent.StartSpec{Session: spec.Session, PromptPath: "/tmp/x/prompt.md"}); err == nil {
		t.Error("no error for a prompt outside a run dir")
	}
	if _, err := workerRunAnnotations(agent.StartSpec{Session: spec.Session, PromptPath: "/data/agentloop/acme/issues/42.meta/run-/prompt.md"}); err == nil {
		t.Error("no error for an empty run timestamp")
	}
}

// TestWorkerRunAnnotationsMatchWorkerKeys locks in the invariant the run
// binding rests on: the annotations the dispatcher writes equal the RunRefs
// run-issue sends, for its run (the output dir) and its session snapshot.
func TestWorkerRunAnnotationsMatchWorkerKeys(t *testing.T) {
	for _, keyspace := range []string{"issues", runstore.ChatRunsDirName} {
		t.Run(keyspace, func(t *testing.T) {
			runDir := filepath.Join("/data/agentloop", "acme", keyspace, "42.meta", "run-20260101T000000Z")
			spec := agent.StartSpec{
				Session:    "agentloop-acme-issue-42-code-g2",
				PromptPath: filepath.Join(runDir, "prompt.md"),
				OutputPath: filepath.Join(runDir, "output.json"),
			}
			ann, err := workerRunAnnotations(spec)
			if err != nil {
				t.Fatalf("workerRunAnnotations: %v", err)
			}
			run, err := runstore.ParseRunDir(filepath.Dir(spec.OutputPath))
			if err != nil {
				t.Fatalf("ParseRunDir(run): %v", err)
			}
			snap, err := runstore.ParseRunDir(runstore.SessionSnapshotKeyDir(filepath.Dir(spec.OutputPath), spec.Session))
			if err != nil {
				t.Fatalf("ParseRunDir(snapshot): %v", err)
			}
			if run.RunTS != ann[workerRunAnnotation] {
				t.Errorf("worker run RunTS %q, annotation %q", run.RunTS, ann[workerRunAnnotation])
			}
			if snap.RunTS != runstore.SessionSnapshotRunTS(ann[workerSessionAnnotation]) {
				t.Errorf("worker snapshot RunTS %q, want %q", snap.RunTS, runstore.SessionSnapshotRunTS(ann[workerSessionAnnotation]))
			}
		})
	}
}
