package ghapp

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

// fakeGitHub serves the endpoints the Minter calls and checks the App JWT.
// Fields the handler and the test both touch are guarded by mu.
type fakeGitHub struct {
	pub   *rsa.PublicKey
	appID string
	mints atomic.Int32

	mu       sync.Mutex
	expires  time.Time
	lastBody map[string]any
	// grant rewrites what the mint answers; nil answers what was asked for.
	grant   func(out map[string]any) map[string]any
	revoked []string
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
	if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
		f.mu.Lock()
		f.revoked = append(f.revoked, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := f.checkJWT(r); err != nil {
		http.Error(w, `{"message":"bad jwt"}`, http.StatusUnauthorized)
		return
	}
	path := strings.ToLower(r.URL.Path) // GitHub ignores case in names
	switch {
	case r.Method == http.MethodGet && path == "/repos/guettli/gitops/installation":
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/repos/guettli/") && strings.HasSuffix(path, "/installation"):
		_, _ = io.WriteString(w, `{"id": 42}`)
	case r.Method == http.MethodPost && path == "/app/installations/42/access_tokens":
		n := f.mints.Add(1)
		time.Sleep(10 * time.Millisecond) // widen the window for concurrent callers
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.lastBody = body
		expires, grant := f.expires, f.grant
		f.mu.Unlock()
		repos := []map[string]string{}
		for _, name := range body["repositories"].([]any) {
			repos = append(repos, map[string]string{"full_name": "guettli/" + name.(string)})
		}
		out := map[string]any{
			"token":        fmt.Sprintf("ghs_test%d", n),
			"expires_at":   expires.Format(time.RFC3339),
			"permissions":  body["permissions"],
			"repositories": repos,
		}
		if grant != nil {
			out = grant(out)
		}
		_ = json.NewEncoder(w).Encode(out)
	default:
		http.Error(w, `{"message":"unexpected"}`, http.StatusTeapot)
	}
}

func newTestMinter(t *testing.T, now *time.Time) (*Minter, *fakeGitHub) {
	t.Helper()
	k, keyPEM := testKey(t)
	f := &fakeGitHub{pub: &k.PublicKey, appID: "123", expires: now.Add(time.Hour)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	m, err := New("123", keyPEM, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return *now }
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
	f.mu.Lock()
	body := f.lastBody
	f.mu.Unlock()
	if got := body["repositories"]; !reflect.DeepEqual(got, []any{"agentloop"}) {
		t.Errorf("repositories = %v, want [agentloop]", got)
	}
	perms, _ := body["permissions"].(map[string]any)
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
	f.mu.Lock()
	f.expires = now.Add(time.Hour)
	f.mu.Unlock()
	tok, err := m.Token(ctx, "GUETTLI", "agentloop") // owner case does not split the cache
	if err != nil {
		t.Fatal(err)
	}
	if n := f.mints.Load(); n != 2 || tok.Value != "ghs_test2" {
		t.Fatalf("mints = %d, token = %q; want a fresh token near expiry", n, tok.Value)
	}
}

func TestTokenConcurrentCallersShareOneMintPerRepo(t *testing.T) {
	now := time.Now()
	m, f := newTestMinter(t, &now)
	repos := []string{"agentloop", "dumpall", "otelhouse"}
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Token(context.Background(), "guettli", repos[i%len(repos)]); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := f.mints.Load(); n != int32(len(repos)) {
		t.Fatalf("mints = %d, want one per repo (%d)", n, len(repos))
	}
}

func TestTokenCallerCanStopWaiting(t *testing.T) {
	now := time.Now()
	m, _ := newTestMinter(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Token(ctx, "guettli", "agentloop"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestTokenCacheIsNotShared(t *testing.T) {
	now := time.Now()
	m, _ := newTestMinter(t, &now)
	a, err := m.Token(context.Background(), "guettli", "agentloop")
	if err != nil {
		t.Fatal(err)
	}
	a.Permissions["workflows"] = "write"
	a.Repositories[0] = "guettli/gitops"
	b, err := m.Token(context.Background(), "guettli", "agentloop")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Permissions["workflows"]; ok || b.Repositories[0] != "guettli/agentloop" {
		t.Fatalf("caller changed the cache: %v %v", b.Permissions, b.Repositories)
	}
}

func TestTokenRejectsWiderGrant(t *testing.T) {
	cases := map[string]func(map[string]any) map[string]any{
		"two repos": func(o map[string]any) map[string]any {
			o["repositories"] = []map[string]string{{"full_name": "guettli/agentloop"}, {"full_name": "guettli/gitops"}}
			return o
		},
		"other repo": func(o map[string]any) map[string]any {
			o["repositories"] = []map[string]string{{"full_name": "guettli/gitops"}}
			return o
		},
		"workflows": func(o map[string]any) map[string]any {
			o["permissions"] = map[string]string{"contents": "write", "workflows": "write"}
			return o
		},
		"checks write": func(o map[string]any) map[string]any {
			o["permissions"] = map[string]string{"checks": "write"}
			return o
		},
	}
	for name, grant := range cases {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			m, f := newTestMinter(t, &now)
			f.grant = grant
			if _, err := m.Token(context.Background(), "guettli", "agentloop"); err == nil {
				t.Fatal("wider grant accepted")
			}
		})
	}
}

func TestTokenIncompleteResponse(t *testing.T) {
	for _, drop := range []string{"token", "expires_at"} {
		t.Run(drop, func(t *testing.T) {
			now := time.Now()
			m, f := newTestMinter(t, &now)
			f.grant = func(o map[string]any) map[string]any { delete(o, drop); return o }
			if _, err := m.Token(context.Background(), "guettli", "agentloop"); err == nil {
				t.Fatal("incomplete response accepted")
			}
		})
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

func TestTokenErrorsCarryNoSecrets(t *testing.T) {
	_, keyPEM := testKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	m, err := New("123", keyPEM, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := m.appJWT()
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Token(context.Background(), "guettli", "agentloop")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401: Bad credentials") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), jwt[:20]) || strings.Contains(err.Error(), "PRIVATE KEY") {
		t.Fatalf("error leaks a secret: %v", err)
	}
}

func TestTokenRejectsBadRepo(t *testing.T) {
	now := time.Now()
	m, _ := newTestMinter(t, &now)
	for _, c := range [][2]string{{"", "x"}, {"o", ""}, {"o", "a/b"}, {"a/b", "c"}, {"..", "x"}, {"o", "."}, {"o", "a b"}, {"o", "a?b"}} {
		if _, err := m.Token(context.Background(), c[0], c[1]); err == nil {
			t.Errorf("Token(%q, %q) succeeded", c[0], c[1])
		}
	}
}

func TestTokenPrintingHidesSecret(t *testing.T) {
	tok := Token{Value: "ghs_secretvalue", Expires: time.Now(), Repositories: []string{"guettli/agentloop"}}
	var logged strings.Builder
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "token", tok)
	for _, out := range []string{fmt.Sprint(tok), fmt.Sprintf("%v %+v %#v %s", tok, tok, tok, tok), logged.String()} {
		if strings.Contains(out, "ghs_secretvalue") {
			t.Fatalf("token value printed: %s", out)
		}
		if !strings.Contains(out, "guettli/agentloop") {
			t.Fatalf("token description missing: %s", out)
		}
	}
}

func TestRevoke(t *testing.T) {
	now := time.Now()
	m, f := newTestMinter(t, &now)
	tok, err := m.Token(context.Background(), "guettli", "agentloop")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Revoke(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !reflect.DeepEqual(f.revoked, []string{tok.Value}) {
		t.Fatalf("revoked = %v", f.revoked)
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
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New("1", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER})); err == nil {
		t.Error("non-RSA key accepted")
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
