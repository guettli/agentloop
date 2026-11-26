package redact

import (
	"os"
	"regexp"
	"sort"
	"strings"
)

// redactionMarker is the placeholder substituted for any redacted secret.
// Matches the marker URLCredentials already uses so the two passes produce
// consistent output.
const redactionMarker = "***"

// minSecretLen is the minimum length of an env var value before it is
// treated as a secret for substring redaction. Short values (a few
// characters) match too aggressively and turn ordinary text into a
// "***"-storm, so anything below this length is skipped.
const minSecretLen = 12

// SecretEnvVars lists the environment variables whose values agentloop
// treats as secrets when redacting text bound for issue/PR/comment
// surfaces. Add new entries here when a new source of secrets is wired
// up so it is automatically scrubbed by Content without further changes.
var SecretEnvVars = []string{
	"GITHUB_TOKEN", "GH_TOKEN", "GITHUB_ADMIN_TOKEN",
	"GITLAB_TOKEN", "GLAB_TOKEN",
	"GITEA_TOKEN", "GITEA_ADMIN_TOKEN",
	"BITBUCKET_TOKEN",
	"FORGE_TOKEN", "FORGE_ADMIN_TOKEN",
	"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
	// Claude subscription credentials that arrive as environment variables:
	// an operator-supplied bearer token, and the long-lived `claude
	// setup-token` output (issue #1352). The agentloop-managed setup-token is
	// never put in this process's environment, so this entry only catches the
	// operator-supplied form — the `sk-ant-` tokenPatterns entry below is what
	// scrubs the managed one if it ever reaches outbound text.
	"ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
	"OPENAI_API_KEY", "OPENROUTER_API_KEY",
	// The model proxy's upstream key (#1585). Only the daemon holds it.
	"MODEL_PROXY_API_KEY",
	"AGENTLOOP_WEBHOOK_SECRET", "AGENTLOOP_TOKEN_ENC_KEY",
	"CLICKHOUSE_DSN", "CLICKHOUSE_PASSWORD",
	"OTEL_CLICKHOUSE_PASSWORD",
}

var (
	// urlCredsRe matches an in-band URL userinfo segment ("user[:password]@"
	// after the scheme) so the credentials can be replaced without
	// disturbing the rest of the URL or the surrounding text.
	urlCredsRe = regexp.MustCompile(`\b(https?://)[^/\s@:]+(?::[^/\s@]*)?@`)

	// tokenPatterns are well-known token shapes that must never appear in
	// outbound text regardless of whether they correspond to an env var on
	// this process. Patterns are kept conservative (long, fixed prefixes)
	// to avoid mangling documentation snippets that mention the format.
	tokenPatterns = []*regexp.Regexp{
		// GitHub personal access (ghp_), OAuth (gho_), user-to-server
		// (ghu_), server-to-server (ghs_) and refresh (ghr_) tokens.
		regexp.MustCompile(`gh[oprsu]_[A-Za-z0-9]{36,}`),
		// GitHub fine-grained personal access tokens.
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
		// GitLab personal access tokens.
		regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`),
		// Anthropic API keys.
		regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`),
		// PEM-encoded private key blocks (RSA, EC, OpenSSH, ...).
		regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`),
	}
)

// Content returns s with any token, key or other known secret replaced
// by "***". Three passes run in order:
//
//  1. Substring replacement of the values currently held in
//     SecretEnvVars (read fresh from the environment on each call so
//     tests and processes that rotate secrets stay in sync).
//  2. Regex stripping of in-band URL userinfo
//     (`https://user:pass@host` -> `https://***@host`).
//  3. Regex matching of well-known token shapes (GitHub
//     classic/PAT/server tokens, GitLab PATs, Anthropic API keys and
//     PEM-encoded private key blocks).
//
// Strings containing no secrets pass through byte-identical. Content is
// idempotent: applying it to already-redacted text is a no-op.
//
// Content is the last line of defense for tracker writes — call it
// before sending any user- or agent-generated text to a forge.
func Content(s string) string {
	if s == "" {
		return s
	}
	for _, v := range secretValuesFromEnv() {
		s = strings.ReplaceAll(s, v, redactionMarker)
	}
	s = urlCredsRe.ReplaceAllString(s, "${1}"+redactionMarker+"@")
	for _, re := range tokenPatterns {
		s = re.ReplaceAllString(s, redactionMarker)
	}
	return s
}

// secretValuesFromEnv returns the de-duplicated, longest-first list of
// env-var values to substring-replace. Reading env on every call keeps
// the package free of init-order assumptions and lets tests use t.Setenv
// without needing a reset hook.
func secretValuesFromEnv() []string {
	seen := make(map[string]struct{}, len(SecretEnvVars))
	values := make([]string, 0, len(SecretEnvVars))
	for _, name := range SecretEnvVars {
		v := os.Getenv(name)
		if len(v) < minSecretLen {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		values = append(values, v)
	}
	// Longest first so a longer secret is replaced before any shorter
	// value that happens to be its prefix.
	sort.Slice(values, func(i, j int) bool {
		return len(values[i]) > len(values[j])
	})
	return values
}
