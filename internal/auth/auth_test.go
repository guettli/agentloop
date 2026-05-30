package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnvTokenDomainSpecific(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "gh-tok")
	t.Setenv("FORGE_TOKEN", "fallback")
	if got := TokenForDomain("github.com"); got != "gh-tok" {
		t.Fatalf("github.com token = %q", got)
	}
}

func TestEnvTokenFallback(t *testing.T) {
	t.Setenv("FORGE_TOKEN", "fallback")
	if got := TokenForDomain("example.com"); got != "fallback" {
		t.Fatalf("unknown domain should use FORGE_TOKEN, got %q", got)
	}
}

func TestConfigFileToken(t *testing.T) {
	// No env tokens; read from forge's config file via XDG_CONFIG_HOME.
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("FORGE_TOKEN", "")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	cfgDir := filepath.Join(xdg, "forge")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[default]\n# comment\n[github.com]\ntype = github\ntoken = from-config\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := TokenForDomain("github.com"); got != "from-config" {
		t.Fatalf("config token = %q, want from-config", got)
	}
	if got := TokenForDomain("gitlab.com"); got != "" {
		t.Fatalf("unconfigured domain = %q, want empty", got)
	}
}
