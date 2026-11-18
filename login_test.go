package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunLogin(t *testing.T) {
	var polls atomic.Int32
	var gotStart map[string]string
	outcome := "approved"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/cli-login/start":
			gotStart = body
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"deviceCode":"dev-secret","userCode":"BCDF-GHJK","verificationUrl":"https://al.example/cli-login","expiresIn":600,"interval":2}`))
		case "/api/v1/cli-login/poll":
			if body["deviceCode"] != "dev-secret" {
				t.Errorf("poll with %q", body["deviceCode"])
			}
			if polls.Add(1) < 3 {
				_, _ = w.Write([]byte(`{"status":"pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"` + outcome + `","token":"agl_tok","user":"alice","keyAdded":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	pub := filepath.Join(dir, "id.pub")
	if err := os.WriteFile(pub, []byte("ssh-ed25519 AAAA laptop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "cfg", "agentloop", "token")
	var out bytes.Buffer
	var slept []time.Duration
	err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL + "/", tokenFile: tokenFile, sshKey: pub},
		func(d time.Duration) { slept = append(slept, d) })
	if err != nil {
		t.Fatal(err)
	}
	if gotStart["publicKey"] != "ssh-ed25519 AAAA laptop" || gotStart["client"] == "" {
		t.Errorf("start body: %v", gotStart)
	}
	if len(slept) != 2 || slept[0] != 2*time.Second {
		t.Errorf("slept %v", slept)
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil || string(b) != "agl_tok\n" {
		t.Fatalf("token file: %q %v", b, err)
	}
	if fi, _ := os.Stat(tokenFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v", fi.Mode().Perm())
	}
	for _, want := range []string{"BCDF-GHJK", "https://al.example/cli-login", "Signed in as alice", "Host agentloop--*", "--server " + ts.URL + " --host-alias %n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	outcome = "denied"
	polls.Store(5)
	if err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL, tokenFile: tokenFile, noSSHKey: true}, func(time.Duration) {}); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("denied: %v", err)
	}
	if gotStart["publicKey"] != "" {
		t.Errorf("--no-ssh-key sent %q", gotStart["publicKey"])
	}

	priv := filepath.Join(dir, "id")
	_ = os.WriteFile(priv, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"), 0o600)
	if err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: ts.URL, tokenFile: tokenFile, sshKey: priv}, func(time.Duration) {}); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Errorf("private key: %v", err)
	}
	if err := runLogin(context.Background(), &out, ts.Client(), loginOptions{server: "ftp://x", tokenFile: tokenFile}, func(time.Duration) {}); err == nil {
		t.Error("ftp server accepted")
	}
}
