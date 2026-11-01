package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func githubSig(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func giteaSig(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name     string
		header   http.Header
		wantProv Provider
		wantName string
		wantRel  bool
	}{
		{
			name:     "github issues is relevant",
			header:   http.Header{"X-Github-Event": []string{"issues"}},
			wantProv: GitHub, wantName: "issues", wantRel: true,
		},
		{
			name:     "github push is ignored",
			header:   http.Header{"X-Github-Event": []string{"push"}},
			wantProv: GitHub, wantName: "push", wantRel: false,
		},
		{
			name:     "github ping is not relevant but classified",
			header:   http.Header{"X-Github-Event": []string{"ping"}},
			wantProv: GitHub, wantName: "ping", wantRel: false,
		},
		{
			name:     "github pull_request_review is relevant (issue #1432)",
			header:   http.Header{"X-Github-Event": []string{"pull_request_review"}},
			wantProv: GitHub, wantName: "pull_request_review", wantRel: true,
		},
		{
			name:     "github check_suite is the CI signal we keep",
			header:   http.Header{"X-Github-Event": []string{"check_suite"}},
			wantProv: GitHub, wantName: "check_suite", wantRel: true,
		},
		{
			name:     "github check_run is dropped (issue #616)",
			header:   http.Header{"X-Github-Event": []string{"check_run"}},
			wantProv: GitHub, wantName: "check_run", wantRel: false,
		},
		{
			name:     "github workflow_run is dropped (issue #616)",
			header:   http.Header{"X-Github-Event": []string{"workflow_run"}},
			wantProv: GitHub, wantName: "workflow_run", wantRel: false,
		},
		{
			name:     "gitea pull_request is relevant",
			header:   http.Header{"X-Gitea-Event": []string{"pull_request"}},
			wantProv: Gitea, wantName: "pull_request", wantRel: true,
		},
		{
			name:     "gitlab merge request hook normalised",
			header:   http.Header{"X-Gitlab-Event": []string{"Merge Request Hook"}},
			wantProv: GitLab, wantName: "merge_request", wantRel: true,
		},
		{
			name:     "gitlab note hook is relevant",
			header:   http.Header{"X-Gitlab-Event": []string{"Note Hook"}},
			wantProv: GitLab, wantName: "note", wantRel: true,
		},
		{
			name:     "no provider header",
			header:   http.Header{},
			wantProv: ProviderUnknown, wantName: "", wantRel: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/x", nil)
			r.Header = tc.header
			got := Detect(r)
			if got.Provider != tc.wantProv {
				t.Errorf("Provider = %q, want %q", got.Provider, tc.wantProv)
			}
			if got.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", got.Name, tc.wantName)
			}
			if got.Relevant != tc.wantRel {
				t.Errorf("Relevant = %v, want %v", got.Relevant, tc.wantRel)
			}
		})
	}
}

func TestVerifyGitHub(t *testing.T) {
	secret := "topsecret"
	body := []byte(`{"hello":"world"}`)

	t.Run("valid signature", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
		r.Header.Set("X-Hub-Signature-256", githubSig(secret, body))
		if err := Verify(GitHub, secret, body, r); err != nil {
			t.Errorf("Verify: %v", err)
		}
	})
	t.Run("missing header", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
		err := Verify(GitHub, secret, body, r)
		if !errors.Is(err, ErrNoSignature) {
			t.Errorf("err = %v, want ErrNoSignature", err)
		}
	})
	t.Run("wrong secret", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
		r.Header.Set("X-Hub-Signature-256", githubSig("nope", body))
		err := Verify(GitHub, secret, body, r)
		if !errors.Is(err, ErrBadSignature) {
			t.Errorf("err = %v, want ErrBadSignature", err)
		}
	})
	t.Run("tampered body", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
		r.Header.Set("X-Hub-Signature-256", githubSig(secret, body))
		err := Verify(GitHub, secret, []byte(`{"hello":"mallory"}`), r)
		if !errors.Is(err, ErrBadSignature) {
			t.Errorf("err = %v, want ErrBadSignature", err)
		}
	})
	t.Run("malformed signature hex", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
		r.Header.Set("X-Hub-Signature-256", "sha256=not-hex!!")
		err := Verify(GitHub, secret, body, r)
		if err == nil || errors.Is(err, ErrNoSignature) {
			t.Errorf("err = %v, want parse error", err)
		}
	})
	t.Run("missing sha256 prefix", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
		r.Header.Set("X-Hub-Signature-256", hex.EncodeToString([]byte("anything")))
		err := Verify(GitHub, secret, body, r)
		if !errors.Is(err, ErrBadSignature) {
			t.Errorf("err = %v, want ErrBadSignature", err)
		}
	})
}

func TestVerifyGitea(t *testing.T) {
	secret := "topsecret"
	body := []byte(`{"foo":1}`)

	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
	r.Header.Set("X-Gitea-Signature", giteaSig(secret, body))
	if err := Verify(Gitea, secret, body, r); err != nil {
		t.Errorf("Verify: %v", err)
	}

	bad := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
	bad.Header.Set("X-Gitea-Signature", giteaSig("other", body))
	if err := Verify(Gitea, secret, body, bad); !errors.Is(err, ErrBadSignature) {
		t.Errorf("err = %v, want ErrBadSignature", err)
	}
}

func TestVerifyGitLab(t *testing.T) {
	secret := "shared-token-1234"
	body := []byte(`{}`)

	good := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
	good.Header.Set("X-Gitlab-Token", secret)
	if err := Verify(GitLab, secret, body, good); err != nil {
		t.Errorf("Verify: %v", err)
	}

	bad := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
	bad.Header.Set("X-Gitlab-Token", "wrong")
	if err := Verify(GitLab, secret, body, bad); !errors.Is(err, ErrBadSignature) {
		t.Errorf("err = %v, want ErrBadSignature", err)
	}

	missing := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
	if err := Verify(GitLab, secret, body, missing); !errors.Is(err, ErrNoSignature) {
		t.Errorf("err = %v, want ErrNoSignature", err)
	}
}

func TestVerifyEmptySecretAlwaysFails(t *testing.T) {
	body := []byte(`{}`)
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(string(body)))
	r.Header.Set("X-Hub-Signature-256", githubSig("", body))
	if err := Verify(GitHub, "", body, r); !errors.Is(err, ErrBadSignature) {
		t.Errorf("err = %v, want ErrBadSignature (empty secret refused)", err)
	}
}

func TestRepoFullName(t *testing.T) {
	cases := []struct {
		name string
		prov Provider
		body string
		want string
	}{
		{"github", GitHub, `{"repository":{"full_name":"guettli/agentloop"}}`, "guettli/agentloop"},
		{"gitea", Gitea, `{"repository":{"full_name":"alice/widgets"}}`, "alice/widgets"},
		{"gitlab", GitLab, `{"project":{"path_with_namespace":"group/proj"}}`, "group/proj"},
		{"empty body", GitHub, ``, ""},
		{"missing repo field", GitHub, `{"action":"opened"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RepoFullName(tc.prov, []byte(tc.body))
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRepoFullNameMalformed(t *testing.T) {
	_, err := RepoFullName(GitHub, []byte("{not-json"))
	if err == nil {
		t.Errorf("expected parse error")
	}
}

func TestPushBranch(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantBranch string
		wantOK     bool
	}{
		{"branch push", `{"ref":"refs/heads/main"}`, "main", true},
		{"nested branch name", `{"ref":"refs/heads/agentloop/issue-42"}`, "agentloop/issue-42", true},
		{"tag push", `{"ref":"refs/tags/v1.2.3"}`, "", false},
		{"bare ref", `{"ref":"main"}`, "", false},
		{"empty branch name", `{"ref":"refs/heads/"}`, "", false},
		{"no ref field", `{"repository":{"full_name":"o/r"}}`, "", false},
		{"empty body", ``, "", false},
		{"not json", `nope`, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := PushBranch([]byte(tc.body))
			if got != tc.wantBranch || ok != tc.wantOK {
				t.Errorf("PushBranch(%q) = (%q, %v), want (%q, %v)", tc.body, got, ok, tc.wantBranch, tc.wantOK)
			}
		})
	}
}

// push must stay out of the default relevant set: it is opt-in per loop and
// handled on its own path (issue #1224).
func TestPushIsNotRelevantByDefault(t *testing.T) {
	if relevantEvents[EventPush] {
		t.Error("push is in relevantEvents; it must stay opt-in per loop")
	}
}
