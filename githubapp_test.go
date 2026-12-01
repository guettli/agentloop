package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// `github-app check` shows what the token grants, revokes it, and never
// prints the token itself.
func TestGitHubAppCheckNeverPrintsToken(t *testing.T) {
	const secret = "ghs_mustnotbeprinted"
	revoked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/guettli/agentloop/installation":
			_, _ = io.WriteString(w, `{"id": 7}`)
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/7/access_tokens":
			_, _ = io.WriteString(w, `{"token":"`+secret+`","expires_at":"`+time.Now().Add(time.Hour).Format(time.RFC3339)+
				`","permissions":{"contents":"write","metadata":"read"},"repositories":[{"full_name":"guettli/agentloop"}]}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/installation/token" && r.Header.Get("Authorization") == "Bearer "+secret:
			revoked = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)

	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := newGitHubAppCheckCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--app-id", "1", "--key-file", keyFile, "--repo", "guettli/agentloop", "--api-url", srv.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check: %v\n%s", err, out.String())
	}
	got := out.String()
	if strings.Contains(got, secret) {
		t.Fatalf("token printed:\n%s", got)
	}
	for _, want := range []string{"repositories: guettli/agentloop", "permission contents: write", "token revoked"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if !revoked {
		t.Error("token not revoked")
	}
}
