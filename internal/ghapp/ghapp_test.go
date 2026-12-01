package ghapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

// fakeGitHub serves the two endpoints the Minter calls and checks the App JWT
// on each request.
type fakeGitHub struct {
	t        *testing.T
	pub      *rsa.PublicKey
	appID    string
	expires  time.Time
	mints    atomic.Int32
	lastBody map[string]any
}

func (f *fakeGitHub) checkJWT(r *http.Request) error {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return errors.New("no bearer")
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(f.pub, crypto.SHA256, sum[:], sig); err != nil {
		return err
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	if c.Iss != f.appID || c.Exp-c.Iat > 600 {
		return fmt.Errorf("bad claims %+v", c)
	}
	return nil
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := f.checkJWT(r); err != nil {
		http.Error(w, `{"message":"bad jwt"}`, http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.EqualFold(r.URL.Path, "/repos/guettli/agentloop/installation"): // GitHub ignores case
		_, _ = io.WriteString(w, `{"id": 42}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"):
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		n := f.mints.Add(1)
		_ = json.NewDecoder(r.Body).Decode(&f.lastBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":        fmt.Sprintf("ghs_test%d", n),
			"expires_at":   f.expires.Format(time.RFC3339),
			"permissions":  f.lastBody["permissions"],
			"repositories": []map[string]string{{"full_name": "guettli/agentloop"}},
		})
	default:
		http.Error(w, `{"message":"unexpected"}`, http.StatusTeapot)
	}
}

func newTestMinter(t *testing.T, now *time.Time) (*Minter, *fakeGitHub) {
	t.Helper()
	k, keyPEM := testKey(t)
	f := &fakeGitHub{t: t, pub: &k.PublicKey, appID: "123", expires: now.Add(time.Hour)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	m, err := New("123", keyPEM, WithBaseURL(srv.URL), WithClock(func() time.Time { return *now }))
	if err != nil {
		t.Fatal(err)
	}
	return m, f
}

func TestTokenIsLimitedToOneRepoAndWorkerPermissions(t *testing.T) {
	now := time.Now()
	m, f := newTestMinter(t, &now)
	tok, err := m.Token(context.Background(), "guettli", "agentloop")
	if err != nil {
		t.Fatal(err)
	}
	if tok.Value != "ghs_test1" {
		t.Fatalf("token = %q", tok.Value)
	}
	if !reflect.DeepEqual(tok.Repositories, []string{"guettli/agentloop"}) || tok.Permissions["contents"] != "write" {
		t.Errorf("token grants = %v %v", tok.Repositories, tok.Permissions)
	}
	if got := f.lastBody["repositories"]; !reflect.DeepEqual(got, []any{"agentloop"}) {
		t.Errorf("repositories = %v, want [agentloop]", got)
	}
	perms, _ := f.lastBody["permissions"].(map[string]any)
	for k, v := range WorkerPermissions {
		if perms[k] != v {
			t.Errorf("permission %s = %v, want %s", k, perms[k], v)
		}
	}
	for _, forbidden := range []string{"workflows", "packages", "administration"} {
		if _, ok := perms[forbidden]; ok {
			t.Errorf("token requests %s", forbidden)
		}
	}
}

func TestTokenIsCachedUntilNearExpiry(t *testing.T) {
	now := time.Now()
	m, f := newTestMinter(t, &now)
	ctx := context.Background()
	for range 3 {
		if _, err := m.Token(ctx, "guettli", "agentloop"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.mints.Load(); n != 1 {
		t.Fatalf("mints = %d, want 1 (cached)", n)
	}
	now = now.Add(51 * time.Minute) // < 10 min left on the 1h token
	f.expires = now.Add(time.Hour)
	tok, err := m.Token(ctx, "GUETTLI", "agentloop") // owner case does not split the cache
	if err != nil {
		t.Fatal(err)
	}
	if n := f.mints.Load(); n != 2 || tok.Value != "ghs_test2" {
		t.Fatalf("mints = %d, token = %q; want a fresh token near expiry", n, tok.Value)
	}
}

func TestTokenNotInstalled(t *testing.T) {
	now := time.Now()
	m, _ := newTestMinter(t, &now)
	_, err := m.Token(context.Background(), "guettli", "gitops")
	if !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("err = %v, want ErrNotInstalled", err)
	}
}

func TestTokenRejectsBadRepo(t *testing.T) {
	now := time.Now()
	m, _ := newTestMinter(t, &now)
	for _, c := range [][2]string{{"", "x"}, {"o", ""}, {"o", "a/b"}, {"a/b", "c"}} {
		if _, err := m.Token(context.Background(), c[0], c[1]); err == nil {
			t.Errorf("Token(%q, %q) succeeded", c[0], c[1])
		}
	}
}

func TestNewKeyFormats(t *testing.T) {
	k, pkcs1 := testKey(t)
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for name, b := range map[string][]byte{"pkcs1": pkcs1, "pkcs8": pkcs8} {
		if _, err := New("1", b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := New("1", []byte("not pem")); err == nil {
		t.Error("non-PEM key accepted")
	}
	if _, err := New(" ", pkcs1); err == nil {
		t.Error("empty app ID accepted")
	}
	p := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(p, pkcs1, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFromFile("1", p); err != nil {
		t.Errorf("NewFromFile: %v", err)
	}
}
