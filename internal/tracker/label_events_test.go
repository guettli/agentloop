package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
)

func TestListIssueLabelEventsUnsupportedOnNonGitHub(t *testing.T) {
	for _, ft := range []forges.ForgeType{forges.Gitea, forges.Forgejo, forges.GitLab, forges.Unknown} {
		t.Run(string(ft), func(t *testing.T) {
			c := &Client{owner: "o", repo: "r", forgeType: ft}
			events, err := c.ListIssueLabelEvents(context.Background(), 1)
			if !errors.Is(err, ErrLabelTimingUnsupported) {
				t.Fatalf("err = %v, want ErrLabelTimingUnsupported", err)
			}
			if events != nil {
				t.Errorf("events = %v, want nil", events)
			}
		})
	}
}

func TestListIssueLabelEventsGitHubFiltersAndOrdersEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/repos/o/r/issues/42/events"; got != want {
			t.Errorf("URL path = %q, want %q", got, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer fake-token" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer fake-token")
		}
		w.Header().Set("Content-Type", "application/json")
		// Mix of labeled, unlabeled and unrelated events. Only the labeled/
		// unlabeled entries with a non-empty label should be returned.
		_, _ = w.Write([]byte(`[
			{"event":"labeled","created_at":"2026-06-09T10:00:00Z","label":{"name":"loop/plan-done"}},
			{"event":"assigned","created_at":"2026-06-09T10:01:00Z"},
			{"event":"labeled","created_at":"2026-06-09T10:05:00Z","label":{"name":"loop/code"}},
			{"event":"unlabeled","created_at":"2026-06-09T10:10:00Z","label":{"name":"loop/plan-done"}},
			{"event":"labeled","created_at":"2026-06-09T10:11:00Z","label":{"name":""}}
		]`))
	}))
	defer srv.Close()

	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "fake-token",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	events, err := cli.ListIssueLabelEvents(context.Background(), 42)
	if err != nil {
		t.Fatalf("ListIssueLabelEvents: %v", err)
	}
	want := []LabelEvent{
		{Name: "loop/plan-done", Action: LabelActionLabeled, CreatedAt: time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)},
		{Name: "loop/code", Action: LabelActionLabeled, CreatedAt: time.Date(2026, 6, 9, 10, 5, 0, 0, time.UTC)},
		{Name: "loop/plan-done", Action: LabelActionUnlabeled, CreatedAt: time.Date(2026, 6, 9, 10, 10, 0, 0, time.UTC)},
	}
	if len(events) != len(want) {
		t.Fatalf("event count = %d, want %d (events=%+v)", len(events), len(want), events)
	}
	for i, e := range events {
		if e != want[i] {
			t.Errorf("events[%d] = %+v, want %+v", i, e, want[i])
		}
	}
}

func TestListIssueLabelEventsGitHubPaginates(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		page := r.URL.Query().Get("page")
		switch page {
		case "1":
			// Advertise a next page so the client follows it.
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/o/r/issues/7/events?page=2>; rel="next"`, "https://api.example"))
			_, _ = w.Write([]byte(`[
				{"event":"labeled","created_at":"2026-06-09T10:00:00Z","label":{"name":"A"}}
			]`))
		case "2":
			// No Link header → terminate pagination.
			_, _ = w.Write([]byte(`[
				{"event":"labeled","created_at":"2026-06-09T10:01:00Z","label":{"name":"B"}}
			]`))
		default:
			t.Errorf("unexpected page=%q", page)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "fake-token",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	events, err := cli.ListIssueLabelEvents(context.Background(), 7)
	if err != nil {
		t.Fatalf("ListIssueLabelEvents: %v", err)
	}
	if calls != 2 {
		t.Errorf("HTTP call count = %d, want 2", calls)
	}
	if len(events) != 2 || events[0].Name != "A" || events[1].Name != "B" {
		t.Errorf("events = %+v, want A then B", events)
	}
}

func TestListIssueLabelEventsGitHubReturnsErrorOnNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	cli := &Client{
		owner:     "o",
		repo:      "r",
		token:     "fake-token",
		forgeType: forges.GitHub,
		apiBase:   srv.URL,
	}
	_, err := cli.ListIssueLabelEvents(context.Background(), 7)
	if err == nil {
		t.Fatal("expected error on HTTP 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error %v should mention status code 500", err)
	}
}

func TestHasNextLink(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{`<https://api.github.com/...?page=2>; rel="next", <https://api.github.com/...?page=10>; rel="last"`, true},
		{`<https://api.github.com/...?page=10>; rel="last"`, false},
		{`<https://api.github.com/...?page=2>; rel="prev"`, false},
	}
	for _, c := range cases {
		if got := hasNextLink(c.in); got != c.want {
			t.Errorf("hasNextLink(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
