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

func TestAdminTokenForDomain(t *testing.T) {
	// Per-domain admin env wins.
	t.Setenv("GITHUB_ADMIN_TOKEN", "gh-admin")
	t.Setenv("GITHUB_TOKEN", "gh-regular")
	if got := AdminTokenForDomain("github.com"); got != "gh-admin" {
		t.Fatalf("github admin token = %q, want gh-admin", got)
	}

	// Codeberg maps to GITEA_ADMIN_TOKEN.
	t.Setenv("GITEA_ADMIN_TOKEN", "gitea-admin")
	if got := AdminTokenForDomain("codeberg.org"); got != "gitea-admin" {
		t.Fatalf("codeberg admin token = %q, want gitea-admin", got)
	}

	// Falls back to the regular token when no admin token is set.
	t.Setenv("GITHUB_ADMIN_TOKEN", "")
	t.Setenv("FORGE_ADMIN_TOKEN", "")
	if got := AdminTokenForDomain("github.com"); got != "gh-regular" {
		t.Fatalf("fallback admin token = %q, want gh-regular (regular token)", got)
	}

	// FORGE_ADMIN_TOKEN is the cross-domain admin fallback.
	t.Setenv("FORGE_ADMIN_TOKEN", "forge-admin")
	if got := AdminTokenForDomain("example.com"); got != "forge-admin" {
		t.Fatalf("unknown-domain admin token = %q, want forge-admin", got)
	}
}

func TestTokenSourceForDomain(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "gh-cli")
	t.Setenv("FORGE_TOKEN", "")
	if got := TokenSourceForDomain("github.com"); got != "GH_TOKEN" {
		t.Fatalf("github.com source = %q, want GH_TOKEN", got)
	}
	t.Setenv("GITHUB_TOKEN", "gh-tok")
	if got := TokenSourceForDomain("github.com"); got != "GITHUB_TOKEN" {
		t.Fatalf("github.com source = %q, want GITHUB_TOKEN", got)
	}
	if got := TokenSourceForDomain("example.com"); got != "" {
		t.Fatalf("unconfigured domain source = %q, want empty", got)
	}
	t.Setenv("FORGE_TOKEN", "fallback")
	if got := TokenSourceForDomain("example.com"); got != "FORGE_TOKEN" {
		t.Fatalf("fallback source = %q, want FORGE_TOKEN", got)
	}
}

func TestIsTokenEnvName(t *testing.T) {
	for _, n := range []string{"GITHUB_TOKEN", "GH_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN", "GITEA_TOKEN", "BITBUCKET_TOKEN", "FORGE_TOKEN"} {
		if !IsTokenEnvName(n) {
			t.Errorf("IsTokenEnvName(%q) = false, want true", n)
		}
	}
	for _, n := range []string{"GITHUB_ADMIN_TOKEN", "FORGE_ADMIN_TOKEN", "OPENROUTER_API_KEY", "PATH", ""} {
		if IsTokenEnvName(n) {
			t.Errorf("IsTokenEnvName(%q) = true, want false", n)
		}
	}
}
