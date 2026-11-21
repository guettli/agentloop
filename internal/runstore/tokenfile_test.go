package runstore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestTokenFileReadPerCall: the token file is read on every RPC, so a token
// that is replaced on disk is used from the next call on.
func TestTokenFileReadPerCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	creds := tokenFile(path)
	for _, tok := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		md, err := creds.GetRequestMetadata(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if md["authorization"] != "Bearer "+tok {
			t.Errorf("authorization = %q, want Bearer %s", md["authorization"], tok)
		}
	}
}

func TestTokenFileErrors(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{empty, filepath.Join(dir, "missing")} {
		if _, err := tokenFile(path).GetRequestMetadata(context.Background()); err == nil {
			t.Errorf("%s: no error", path)
		}
		if _, err := New(Config{Endpoint: "localhost:1", TokenFile: path}); err == nil {
			t.Errorf("New with %s: no error", path)
		}
	}
	if _, err := New(Config{Endpoint: "localhost:1", Token: "a", TokenFile: empty}); err == nil {
		t.Error("New accepted both a token and a token file")
	}
}
