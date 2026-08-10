package tracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"
)

// TestCheckRepoWriteAccessUnauthorized covers the issue-#973 incident: a 401
// from the write-access probe is classified as an auth failure (IsAuthFailure),
// distinct from the generic "get repo: HTTP 401" tick error and from a
// rate-limit. The response's token-expiry header is threaded onto the error.
func TestCheckRepoWriteAccessUnauthorized(t *testing.T) {
	exp := "2026-08-24 09:36:12 UTC"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(tokenExpiryHeader, exp)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message": "Bad credentials"}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "expired", forgeType: forges.GitHub, apiBase: srv.URL}

	err := cli.CheckRepoWriteAccess(context.Background())
	if err == nil {
		t.Fatal("expected a 401 to surface as an error")
	}
	authFail, gotExp := IsAuthFailure(err)
	if !authFail {
		t.Fatalf("IsAuthFailure = false for a 401; err = %v", err)
	}
	want, _ := parseTokenExpiry(exp)
	if !gotExp.Equal(want) {
		t.Fatalf("auth error expiry = %v, want %v", gotExp, want)
	}
	// A 401 must not be misread as a rate-limit.
	if limited, _, _ := IsRateLimitDetail(err); limited {
		t.Fatalf("401 misclassified as a rate-limit: %v", err)
	}
}

// TestForgeTokenExpiryCapturedOnSuccess covers the heads-up path: a healthy
// probe whose response carries the token-expiry header refreshes the Client's
// cached expiry so the loop can render "expires in N days".
func TestForgeTokenExpiryCapturedOnSuccess(t *testing.T) {
	exp := "2026-08-24 09:36:12 UTC"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(tokenExpiryHeader, exp)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"permissions": {"push": true}}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", forgeType: forges.GitHub, apiBase: srv.URL}

	if _, ok := cli.ForgeTokenExpiry(); ok {
		t.Fatal("expiry should be unknown before any call")
	}
	if err := cli.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("CheckRepoWriteAccess: %v", err)
	}
	got, ok := cli.ForgeTokenExpiry()
	if !ok {
		t.Fatal("ForgeTokenExpiry should be known after a call that returned the header")
	}
	want, _ := parseTokenExpiry(exp)
	if !got.Equal(want) {
		t.Fatalf("ForgeTokenExpiry = %v, want %v", got, want)
	}
}

func TestParseTokenExpiry(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		want time.Time
	}{
		{"2026-08-24 09:36:12 UTC", true, time.Date(2026, 8, 24, 9, 36, 12, 0, time.UTC)},
		{"2026-08-24 09:36:12 +0000", true, time.Date(2026, 8, 24, 9, 36, 12, 0, time.UTC)},
		{"2026-08-24T09:36:12Z", true, time.Date(2026, 8, 24, 9, 36, 12, 0, time.UTC)},
		{"", false, time.Time{}},
		{"not a date", false, time.Time{}},
	}
	for _, tc := range cases {
		got, ok := parseTokenExpiry(tc.in)
		if ok != tc.ok {
			t.Errorf("parseTokenExpiry(%q) ok = %v, want %v", tc.in, ok, tc.ok)
			continue
		}
		if ok && !got.Equal(tc.want) {
			t.Errorf("parseTokenExpiry(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestIsAuthFailureIgnoresOtherErrors guards the classifier against
// false positives on unrelated errors.
func TestIsAuthFailureIgnoresOtherErrors(t *testing.T) {
	if ok, _ := IsAuthFailure(nil); ok {
		t.Fatal("nil error must not be an auth failure")
	}
	if ok, _ := IsAuthFailure(ErrNoWriteAccess); ok {
		t.Fatal("ErrNoWriteAccess must not be an auth failure")
	}
}
