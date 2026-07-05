package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeHooksAPI simulates the GitHub/Gitea hooks endpoints and records what the
// installer did.
type fakeHooksAPI struct {
	existing   []hook
	created    *hook
	patchedURL string
	deletedID  int64
}

func (f *fakeHooksAPI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/hooks", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(f.existing)
		case http.MethodPost:
			var h hook
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &h)
			f.created = &h
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(h)
		}
	})
	mux.HandleFunc("/repos/o/r/hooks/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			// Parse the trailing ID out of /repos/o/r/hooks/<id>.
			var id int64
			_, _ = fmt.Sscanf(r.URL.Path, "/repos/o/r/hooks/%d", &id)
			f.deletedID = id
			w.WriteHeader(http.StatusNoContent)
		default:
			var h hook
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &h)
			f.patchedURL = h.Config.URL
			_ = json.NewEncoder(w).Encode(h)
		}
	})
	return mux
}

func TestEnsureWebhookCreatesWhenAbsent(t *testing.T) {
	f := &fakeHooksAPI{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	err := ensureWebhookGitHubLike(context.Background(), srv.URL, "Bearer x", "o", "r",
		"https://hook.example/webhooks/loop", "sekret", webhookEventsGitHub, "web")
	if err != nil {
		t.Fatalf("ensureWebhook: %v", err)
	}
	if f.created == nil {
		t.Fatal("no hook created")
	}
	if f.created.Config.URL != "https://hook.example/webhooks/loop" || f.created.Config.Secret != "sekret" {
		t.Fatalf("created hook wrong: %+v", f.created.Config)
	}
	if f.created.Name != "web" || !f.created.Active {
		t.Fatalf("created hook metadata wrong: %+v", f.created)
	}
}

func TestEnsureWebhookUpdatesWhenPresent(t *testing.T) {
	f := &fakeHooksAPI{existing: []hook{{ID: 42}}}
	f.existing[0].Config.URL = "https://hook.example/webhooks/loop"
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	err := ensureWebhookGitHubLike(context.Background(), srv.URL, "token x", "o", "r",
		"https://hook.example/webhooks/loop", "sekret", webhookEventsGitea, "gitea")
	if err != nil {
		t.Fatalf("ensureWebhook: %v", err)
	}
	if f.created != nil {
		t.Fatal("should have updated, not created")
	}
	if f.patchedURL != "https://hook.example/webhooks/loop" {
		t.Fatalf("patched wrong hook: %q", f.patchedURL)
	}
}

// TestRemoveWebhookDeletesMatchingHook pins that RemoveWebhook finds the hook
// by delivery URL and issues a DELETE against the trailing /hooks/<id>.
func TestRemoveWebhookDeletesMatchingHook(t *testing.T) {
	f := &fakeHooksAPI{existing: []hook{{ID: 77}}}
	f.existing[0].Config.URL = "https://hook.example/webhooks/loop"
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	err := removeWebhookGitHubLike(context.Background(), srv.URL, "Bearer x", "o", "r",
		"https://hook.example/webhooks/loop")
	if err != nil {
		t.Fatalf("removeWebhook: %v", err)
	}
	if f.deletedID != 77 {
		t.Fatalf("deleted id = %d, want 77", f.deletedID)
	}
}

// TestRemoveWebhookIdempotentWhenAbsent pins the idempotent case: no
// matching delivery URL means nothing to do, and RemoveWebhook must NOT
// return an error so the caller's decommission flow can log-and-continue.
func TestRemoveWebhookIdempotentWhenAbsent(t *testing.T) {
	f := &fakeHooksAPI{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	err := removeWebhookGitHubLike(context.Background(), srv.URL, "Bearer x", "o", "r",
		"https://hook.example/webhooks/loop")
	if err != nil {
		t.Fatalf("removeWebhook: %v", err)
	}
	if f.deletedID != 0 {
		t.Fatalf("deletedID = %d, want 0 (no hook to remove)", f.deletedID)
	}
}
