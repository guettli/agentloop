package forgeapi

import (
	"context"
	"net/http"
	"testing"
)

func TestNormalizeRoute(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"/repos/foo/bar/issues/42/comments?per_page=100", "/repos/{owner}/{repo}/issues/{n}/comments"},
		{"/repos/foo/bar/issues/42", "/repos/{owner}/{repo}/issues/{n}"},
		{"/repos/foo/bar/pulls/7/comments", "/repos/{owner}/{repo}/pulls/{n}/comments"},
		{"/repos/foo/bar/branches/issue-512-fix", "/repos/{owner}/{repo}/branches/{branch}"},
		{"/repos/foo/bar/branches/main", "/repos/{owner}/{repo}/branches/{branch}"},
		{"/repos/foo/bar/labels/loop%2Fcode", "/repos/{owner}/{repo}/labels/{name}"},
		{"/repos/foo/bar/commits/8e4b1c0c11/statuses", "/repos/{owner}/{repo}/commits/{sha}/statuses"},
		{"/repos/foo/bar/actions/runs/9999", "/repos/{owner}/{repo}/actions/runs/{n}"},
		{"/repos/foo/bar/hooks/12345", "/repos/{owner}/{repo}/hooks/{n}"},
		{"/repos/foo/bar/issues/42/events", "/repos/{owner}/{repo}/issues/{n}/events"},
		{"/repos/foo/bar/issues/42/timeline?per_page=100", "/repos/{owner}/{repo}/issues/{n}/timeline"},
		{"/user", "/user"},
		{"/user/repository_invitations", "/user/repository_invitations"},
		{"/api/v1/repos/foo/bar/branches/topic/with/slashes", "/repos/{owner}/{repo}/branches/{branch}/with/slashes"},
		{"/api/v3/repos/foo/bar/issues/1", "/repos/{owner}/{repo}/issues/{n}"},
		{"/api/v4/projects/42/issues/77", "/projects/{n}/issues/{n}"},
		{"/", "/"},
		{"", "/"},
		// Numeric-but-not-after-known-key: the trailing 1 is still safe to template.
		{"/repos/foo/bar/issues/comments/1", "/repos/{owner}/{repo}/issues/comments/{n}"},
	} {
		if got := NormalizeRoute(tc.in); got != tc.want {
			t.Errorf("NormalizeRoute(%q): want %q, got %q", tc.in, tc.want, got)
		}
	}
}

func TestSplitRepo(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"/repos/foo/bar/issues/1", "foo/bar", true},
		{"/api/v3/repos/foo/bar/branches/main", "foo/bar", true},
		{"/api/v4/projects/42/issues", "project/42", true},
		{"/user", "", false},
		{"/repos/foo", "", false},
	} {
		got, ok := SplitRepo(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("SplitRepo(%q): want (%q,%v), got (%q,%v)", tc.in, tc.want, tc.ok, got, ok)
		}
	}
}

func TestParseRateLimit(t *testing.T) {
	h := http.Header{}
	h.Set("X-RateLimit-Limit", "5000")
	h.Set("X-RateLimit-Remaining", "4321")
	h.Set("X-RateLimit-Used", "679")
	h.Set("X-RateLimit-Resource", "core")
	got := ParseRateLimit(h)
	if !got.HasBudget() || got.Limit != 5000 || got.Remaining != 4321 || got.Used != 679 || got.Resource != "core" {
		t.Errorf("github headers: got %+v", got)
	}

	// GitLab style: no Used, derive.
	h = http.Header{}
	h.Set("RateLimit-Limit", "600")
	h.Set("RateLimit-Remaining", "599")
	got = ParseRateLimit(h)
	if !got.HasBudget() || got.Limit != 600 || got.Remaining != 599 || got.Used != 1 || got.Resource != "core" {
		t.Errorf("gitlab headers: got %+v", got)
	}

	// Nothing surfaced.
	got = ParseRateLimit(http.Header{})
	if got.HasBudget() {
		t.Errorf("empty headers should report no budget; got %+v", got)
	}
}

func TestWithLoop(t *testing.T) {
	ctx := context.Background()
	if got := LoopFromContext(ctx); got != "" {
		t.Errorf("bare ctx: want empty, got %q", got)
	}
	ctx = WithLoop(ctx, "agentloop")
	if got := LoopFromContext(ctx); got != "agentloop" {
		t.Errorf("after WithLoop: want %q, got %q", "agentloop", got)
	}
	// Nil context must not panic.
	if got := LoopFromContext(nil); got != "" { //nolint:staticcheck // intentional nil ctx for nil-safety check
		t.Errorf("nil ctx: want empty, got %q", got)
	}
}
