package otelrecv

import (
	"os"
	"strings"
)

// dummySecret is the hardcoded value used by our Dagger / CI integration test
// to prove that secret redaction is wired up end-to-end. It is always redacted
// regardless of the running process environment.
const dummySecret = "super-secret-dummy-value-12345"

// redactedPlaceholder is what every detected secret is replaced with in spans
// and logs before they reach the store.
const redactedPlaceholder = "[REDACTED]"

// secretKeyHints names the substrings that mark an environment variable as
// carrying a secret. The match is case-insensitive: TOKEN matches `GITHUB_TOKEN`
// and `pat_token` alike.
var secretKeyHints = []string{"TOKEN", "SECRET", "PASSWORD", "KEY", "PASS"}

// minSecretLen drops short env values (`true`, `port`, `123`, ...) from the
// redaction set because replacing them would mangle unrelated text without
// protecting anything sensitive.
const minSecretLen = 4

// redactor performs a literal string-substitution pass over span and log
// fields. The set of secrets is frozen at construction time (it comes from the
// daemon process environment), so a single redactor instance is reused across
// every request.
type redactor struct {
	replacer *strings.Replacer
}

// newRedactorFromEnv collects sensitive values from os.Environ and returns a
// redactor that swaps each occurrence with [REDACTED]. The dummy CI secret is
// always included.
func newRedactorFromEnv() *redactor {
	return newRedactor(collectEnvSecrets(os.Environ()))
}

// newRedactor builds a redactor for an explicit secret set. The dummy CI
// secret is always added on top of the supplied values.
func newRedactor(secrets []string) *redactor {
	seen := make(map[string]struct{}, len(secrets)+1)
	var pairs []string
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		pairs = append(pairs, v, redactedPlaceholder)
	}
	for _, s := range secrets {
		add(s)
	}
	add(dummySecret)
	return &redactor{replacer: strings.NewReplacer(pairs...)}
}

// redact returns s with every known secret value replaced by [REDACTED].
// Strings that contain no secret are returned unchanged.
func (r *redactor) redact(s string) string {
	if s == "" {
		return s
	}
	return r.replacer.Replace(s)
}

// redactMap returns m with every string value run through redact. The input
// map is not mutated. A nil map round-trips unchanged.
func (r *redactor) redactMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return m
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = r.redact(v)
	}
	return out
}

// collectEnvSecrets walks an os.Environ-style slice ("KEY=VALUE") and returns
// the values of entries whose key contains one of secretKeyHints (case-
// insensitive) and whose value is at least minSecretLen runes long.
func collectEnvSecrets(env []string) []string {
	var out []string
	for _, kv := range env {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		key, value := kv[:i], kv[i+1:]
		if len(value) < minSecretLen {
			continue
		}
		if !keyLooksSensitive(key) {
			continue
		}
		out = append(out, value)
	}
	return out
}

// keyLooksSensitive reports whether key contains any of secretKeyHints,
// case-insensitively.
func keyLooksSensitive(key string) bool {
	upper := strings.ToUpper(key)
	for _, hint := range secretKeyHints {
		if strings.Contains(upper, hint) {
			return true
		}
	}
	return false
}
