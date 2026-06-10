// Package auth resolves a forge API token for a domain the same way the forge
// CLI does: domain-specific environment variables, then a FORGE_TOKEN fallback,
// then the per-domain token in forge's own config file
// ($XDG_CONFIG_HOME/forge/config, falling back to ~/.config/forge/config).
//
// forge's resolver lives in its internal/ packages and cannot be imported, so
// this mirrors it.
package auth

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// TokenForDomain returns the API token for domain, or "" if none is configured.
func TokenForDomain(domain string) string {
	if t := envToken(domain); t != "" {
		return t
	}
	return configToken(domain)
}

// AdminTokenForDomain returns the elevated ("project admin") forge token for
// domain — used for privileged operations the day-to-day loop token is not
// scoped for, currently auto-installing webhooks (admin:repo_hook on GitHub,
// repo-admin on Gitea/Forgejo). See issue #313.
//
// Clear per-domain mapping (the env vars belong in the agentloop-secrets
// Secret):
//
//	github.com   -> GITHUB_ADMIN_TOKEN
//	codeberg.org -> GITEA_ADMIN_TOKEN
//	gitlab.com   -> GITLAB_ADMIN_TOKEN
//	(any)        -> FORGE_ADMIN_TOKEN
//
// When no admin token is configured it falls back to the regular
// TokenForDomain, so a deployment without an admin token still attempts the
// operation (and fails with a clear permission error) rather than silently
// skipping it.
func AdminTokenForDomain(domain string) string {
	if t := adminEnvToken(domain); t != "" {
		return t
	}
	return TokenForDomain(domain)
}

func adminEnvToken(domain string) string {
	switch domain {
	case "github.com":
		if t := os.Getenv("GITHUB_ADMIN_TOKEN"); t != "" {
			return t
		}
	case "codeberg.org":
		if t := os.Getenv("GITEA_ADMIN_TOKEN"); t != "" {
			return t
		}
	case "gitlab.com":
		if t := os.Getenv("GITLAB_ADMIN_TOKEN"); t != "" {
			return t
		}
	}
	return os.Getenv("FORGE_ADMIN_TOKEN")
}

func envToken(domain string) string {
	switch domain {
	case "github.com":
		if t := os.Getenv("GITHUB_TOKEN"); t != "" {
			return t
		}
		if t := os.Getenv("GH_TOKEN"); t != "" {
			return t
		}
	case "gitlab.com":
		if t := os.Getenv("GITLAB_TOKEN"); t != "" {
			return t
		}
		if t := os.Getenv("GLAB_TOKEN"); t != "" {
			return t
		}
	case "codeberg.org":
		if t := os.Getenv("GITEA_TOKEN"); t != "" {
			return t
		}
	case "bitbucket.org":
		if t := os.Getenv("BITBUCKET_TOKEN"); t != "" {
			return t
		}
	}
	// FORGE_TOKEN is the fallback for any domain.
	return os.Getenv("FORGE_TOKEN")
}

// configToken reads the per-domain token from forge's user config file.
func configToken(domain string) string {
	path := userConfigPath()
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && line[len(line)-1] == ']' {
			section = line[1 : len(line)-1]
			continue
		}
		if section != domain {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(key) == "token" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// userConfigPath mirrors forge's UserConfigPath: $XDG_CONFIG_HOME/forge/config
// or ~/.config/forge/config.
func userConfigPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "forge", "config")
}
