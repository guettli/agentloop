package redact

import (
	"strings"
	"testing"
)

// clearSecretEnv unsets every variable in SecretEnvVars for the duration of
// the test so a token leaking in from the developer's shell does not
// inadvertently match (and redact) test-only marker strings.
func clearSecretEnv(t *testing.T) {
	t.Helper()
	for _, name := range SecretEnvVars {
		t.Setenv(name, "")
	}
}

func TestContentEmpty(t *testing.T) {
	if got := Content(""); got != "" {
		t.Errorf("Content(\"\") = %q, want empty", got)
	}
}

func TestContentNoSecrets(t *testing.T) {
	clearSecretEnv(t)
	in := "plain markdown body with no secrets, just text"
	if got := Content(in); got != in {
		t.Errorf("Content mutated secret-free input: %q -> %q", in, got)
	}
}

func TestContentRedactsEnvSecrets(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("GITHUB_TOKEN", "tokvalueXYZ12345678901234567890")
	t.Setenv("ANTHROPIC_API_KEY", "apikeyABCDEFGHIJKLMNOPQRSTUVWXYZ")
	in := "gh=tokvalueXYZ12345678901234567890 anth=apikeyABCDEFGHIJKLMNOPQRSTUVWXYZ"
	got := Content(in)
	for _, secret := range []string{"tokvalueXYZ12345678901234567890", "apikeyABCDEFGHIJKLMNOPQRSTUVWXYZ"} {
		if strings.Contains(got, secret) {
			t.Errorf("secret %q leaked through Content: %q", secret, got)
		}
	}
	want := "gh=*** anth=***"
	if got != want {
		t.Errorf("Content() = %q, want %q", got, want)
	}
}

func TestContentRedactsClickHousePassword(t *testing.T) {
	clearSecretEnv(t)
	// The bare password must be scrubbed even when it appears on its own
	// (e.g. surfaced by a driver error), not only as part of CLICKHOUSE_DSN.
	pw := "chpasswordABCDEF0123456789abcdef"
	t.Setenv("CLICKHOUSE_PASSWORD", pw)
	t.Setenv("CLICKHOUSE_DSN", "clickhouse://default:"+pw+"@clickhouse.otelhouse.svc:9000/agentloop")
	got := Content("connect failed: password=" + pw + " dsn=clickhouse://default:" + pw + "@clickhouse.otelhouse.svc:9000/agentloop")
	if strings.Contains(got, pw) {
		t.Errorf("ClickHouse password leaked through Content: %q", got)
	}
}

func TestContentRedactsOtelClickHousePassword(t *testing.T) {
	clearSecretEnv(t)
	// The prod-scoped observability read password (issue #1132) — passed to
	// clickhouse-client as --password — must be scrubbed from any agent output
	// bound for an issue/PR just like the tenant-scoped CLICKHOUSE_PASSWORD is.
	pw := "otelReadPW0123456789abcdef"
	t.Setenv("OTEL_CLICKHOUSE_PASSWORD", pw)
	got := Content("clickhouse-client --password " + pw + " --query 'select 1'")
	if strings.Contains(got, pw) {
		t.Errorf("OTEL_CLICKHOUSE_PASSWORD leaked through Content: %q", got)
	}
}

func TestContentSkipsShortEnvValues(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("GITHUB_TOKEN", "short") // below minSecretLen
	in := "no short here"
	if got := Content(in); got != in {
		t.Errorf("Content unexpectedly mutated short-env input: %q", got)
	}
}

func TestContentSkipsEmptyEnvValues(t *testing.T) {
	clearSecretEnv(t)
	// An unset (empty) env var must never be used as a substring key, or
	// strings.ReplaceAll would shred every byte of the input.
	in := "abc def"
	if got := Content(in); got != in {
		t.Errorf("Content mutated input with empty env: %q -> %q", in, got)
	}
}

func TestContentRedactsURLCredentials(t *testing.T) {
	clearSecretEnv(t)
	cases := []struct{ name, in, want string }{
		{
			name: "user_and_password",
			in:   "clone https://alice:s3cret@github.com/x/y",
			want: "clone https://***@github.com/x/y",
		},
		{
			name: "token_only_userinfo",
			in:   "git clone https://abcdef0123456789@gitlab.com/x/y now",
			want: "git clone https://***@gitlab.com/x/y now",
		},
		{
			name: "no_credentials_unchanged",
			in:   "see https://github.com/x/y",
			want: "see https://github.com/x/y",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Content(tc.in); got != tc.want {
				t.Errorf("Content(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestContentRedactsTokenPatterns(t *testing.T) {
	clearSecretEnv(t)
	cases := []struct{ name, in, want string }{
		{
			name: "github_classic",
			in:   "use ghp_" + strings.Repeat("A", 36) + " now",
			want: "use *** now",
		},
		{
			name: "github_server",
			in:   "tok ghs_" + strings.Repeat("B", 36) + " end",
			want: "tok *** end",
		},
		{
			name: "github_pat_fine_grained",
			in:   "x github_pat_" + strings.Repeat("C", 60) + " y",
			want: "x *** y",
		},
		{
			name: "gitlab_pat",
			in:   "key glpat-" + strings.Repeat("D", 20) + " here",
			want: "key *** here",
		},
		{
			name: "anthropic_api_key",
			in:   "claude sk-ant-" + strings.Repeat("E", 30) + " done",
			want: "claude *** done",
		},
		{
			name: "private_key_block",
			in:   "line\n-----BEGIN RSA PRIVATE KEY-----\nABCDEF\n-----END RSA PRIVATE KEY-----\nline",
			want: "line\n***\nline",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Content(tc.in); got != tc.want {
				t.Errorf("Content(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestContentRedactsMultipleSecrets(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("GITHUB_TOKEN", "envtokvaluelong12345678901234567")
	in := "env=envtokvaluelong12345678901234567 pat=ghp_" + strings.Repeat("Z", 36) +
		" url=https://u:p@host.example/repo"
	got := Content(in)
	want := "env=*** pat=*** url=https://***@host.example/repo"
	if got != want {
		t.Errorf("Content() = %q, want %q", got, want)
	}
}

func TestContentIdempotent(t *testing.T) {
	clearSecretEnv(t)
	t.Setenv("GITHUB_TOKEN", "envtokvaluelong12345678901234567")
	in := "tok=envtokvaluelong12345678901234567 url=https://u:p@x.example/r ghp=ghp_" +
		strings.Repeat("A", 36)
	once := Content(in)
	twice := Content(once)
	if once != twice {
		t.Errorf("Content not idempotent:\nonce  = %q\ntwice = %q", once, twice)
	}
}
