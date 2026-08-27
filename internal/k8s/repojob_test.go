package k8s

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDispatchRepoJobNoTTLAndLabels(t *testing.T) {
	var last Job
	var count int
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		count++
		_ = json.NewDecoder(r.Body).Decode(&last)
		_ = json.NewEncoder(w).Encode(last)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := &JobDispatcher{
		Client:    &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}},
		Namespace: "agentloop",
		LoopName:  "acme",
	}
	labels := map[string]string{"agentloop.io/repo-trigger": "dns-sync", "agentloop.io/loop": "acme"}
	pod := PodSpec{"restartPolicy": "Never", "serviceAccountName": "agentloop-repo-job",
		"automountServiceAccountToken": false,
		"containers":                   []any{map[string]any{"name": "run", "image": "img:1"}}}

	name, err := d.DispatchRepoJob(context.Background(), "dns-sync", 1, labels, pod, 0, 600)
	if err != nil {
		t.Fatalf("DispatchRepoJob: %v", err)
	}
	if count != 1 {
		t.Fatalf("CreateJob called %d times", count)
	}
	if last.Spec.TTLSecondsAfterFinished != nil {
		t.Error("TTLSecondsAfterFinished must be unset for repo-triggered jobs")
	}
	if last.Spec.ActiveDeadlineSeconds == nil || *last.Spec.ActiveDeadlineSeconds != 600 {
		t.Errorf("ActiveDeadlineSeconds = %v", last.Spec.ActiveDeadlineSeconds)
	}
	if last.Metadata.Labels["agentloop.io/repo-trigger"] != "dns-sync" {
		t.Errorf("labels = %v", last.Metadata.Labels)
	}
	if last.Spec.Template.Spec["serviceAccountName"] != "agentloop-repo-job" {
		t.Errorf("SA not carried into pod spec: %v", last.Spec.Template.Spec)
	}
	if name != last.Metadata.Name {
		t.Errorf("returned name %q != created %q", name, last.Metadata.Name)
	}
}

func TestRepoJobPhase(t *testing.T) {
	cases := []struct {
		name   string
		status JobStatus
		code   int
		want   RepoJobPhase
	}{
		{"running", JobStatus{Active: 1}, 200, RepoJobRunning},
		{"succeeded", JobStatus{Succeeded: 1}, 200, RepoJobSucceeded},
		{"failed", JobStatus{Failed: 1}, 200, RepoJobFailed},
		{"gone", JobStatus{}, 404, RepoJobGone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/apis/batch/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
				if c.code != 200 {
					w.WriteHeader(c.code)
					_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "code": c.code})
					return
				}
				_ = json.NewEncoder(w).Encode(Job{Status: c.status})
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()
			d := &JobDispatcher{
				Client:    &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}},
				Namespace: "agentloop",
			}
			got, err := d.RepoJobPhase(context.Background(), "agentloop-acme-repojob-dns-sync-a1")
			if err != nil {
				t.Fatalf("RepoJobPhase: %v", err)
			}
			if got != c.want {
				t.Errorf("phase = %q want %q", got, c.want)
			}
		})
	}
}
