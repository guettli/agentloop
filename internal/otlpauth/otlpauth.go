// Package otlpauth builds an [http.Client] that presents a Kubernetes
// ServiceAccount token as the OTLP gateway's bearer credential, reading it
// from a projected token file on every request so the kubelet's hourly
// rotation cannot leave a stale token in the header.
//
// Why this exists (issue #791): the otelhouse gateway accepts either a
// long-lived tenant JWT (OTEL_EXPORTER_OTLP_HEADERS as-is) or a rotating
// projected ServiceAccount token. The static-header path stays the answer for
// producers outside the cluster (Dagger, ad-hoc CLI use) — a rotating token
// per request only works when the file the kubelet rewrites is on disk.
//
// The token is intentionally NOT cached across requests. The failure mode this
// package is here to prevent is exactly "read once, serve stale for the next
// hour"; the file is small and page-cached, so a per-request read costs almost
// nothing beside a syscall pair. A stale token surfaces as 401s the gateway
// silently drops — the whole point of the rewrite is that we can never observe
// that from inside the exporter.
package otlpauth

import (
	"fmt"
	"net/http"
	"os"
	"strings"
)

// TokenFileEnv is the environment variable that names the projected token
// file. When it is set, the wired-up http.Client presents the file's contents
// as a bearer token on every request; when it is unset the exporters keep
// today's behaviour of honouring OTEL_EXPORTER_OTLP_HEADERS as-is.
const TokenFileEnv = "AGENTLOOP_OTLP_TOKEN_FILE"

// HTTPClient returns an *http.Client that adds Authorization: Bearer <token>
// to every request, reading <token> from the file named by [TokenFileEnv] on
// each request. When [TokenFileEnv] is unset it returns (nil, nil) — callers
// must fall through to the exporter's default client so the static header
// path stays wired up.
func HTTPClient() (*http.Client, error) {
	path := os.Getenv(TokenFileEnv)
	if path == "" {
		return nil, nil
	}
	// Fail loudly at wiring time if the file is missing or unreadable: an
	// exporter with a broken auth transport must not silently send
	// unauthenticated batches the gateway drops. A caller that would rather
	// degrade to no telemetry than crash logs the error and skips wiring.
	if _, err := readToken(path); err != nil {
		return nil, err
	}
	return &http.Client{Transport: &tokenRoundTripper{path: path}}, nil
}

// tokenRoundTripper stamps Authorization: Bearer <token> onto each request,
// reading the token from path every time. base is the RoundTripper the header
// is stamped onto — nil means [http.DefaultTransport].
type tokenRoundTripper struct {
	base http.RoundTripper
	path string
}

// RoundTrip re-reads the token file on each request. If the read fails the
// request is not sent: sending it without an Authorization header would look
// like a valid export from the exporter's side while the gateway silently
// drops the batch, which is precisely the "telemetry looked healthy but no
// rows appeared" failure this package exists to prevent.
func (t *tokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := readToken(t.path)
	if err != nil {
		return nil, fmt.Errorf("otlpauth: read token: %w", err)
	}
	// Clone before mutating: net/http may retry a request, and RoundTripper's
	// contract forbids modifying the caller's headers.
	req2 := req.Clone(req.Context())
	req2.Header.Set("Authorization", "Bearer "+tok)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req2)
}

// readToken reads path and trims trailing whitespace so a stray newline in the
// projected file does not corrupt the header. An empty file is treated as an
// error for the same reason as a missing file: an empty bearer would send an
// unauthenticated request that the gateway drops without ever telling us.
func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimRight(string(b), " \t\r\n")
	if tok == "" {
		return "", fmt.Errorf("otlpauth: token file %s is empty", path)
	}
	return tok, nil
}
