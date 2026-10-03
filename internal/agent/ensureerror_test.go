package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures below are REAL acpx output, captured by running
//
//	acpx --verbose --format json gemini sessions ensure --name <n>
//
// in a scratch clone (see issue #1411). They are not hand-written guesses: the
// whole bug was that the shape we assumed ("the message carries the cause") is
// not the shape acpx emits, so a fixture built from the assumption would have
// passed while the shipped extractor returned nothing useful.
const (
	// A rejected --model. The cause is entirely in `message`; `data` is acpx's
	// own routing metadata and adds nothing a reader wants.
	realModelRejected = `[acpx] spawning agent: gemini --acp
[acpx] initialized protocol version 1
Project hooks disabled because the folder is not trusted.
[STARTUP] Phase 'cli_startup' was started but never ended. Skipping metrics.
{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"Cannot apply --model \"no-such-model-xyz\": the ACP agent did not advertise that model. Available models: auto, gemini-3.1-pro-preview, gemini-2.5-pro.","data":{"acpxCode":"RUNTIME","origin":"cli","sessionId":"unknown"}}}`

	// An auth failure surfaced through session/load. Note the `Error handling
	// request {…}` block: that is gemini's own stderr, reaching us only because
	// ensureSessionArgs now passes --verbose.
	realAuthRequired = `Project hooks disabled because the folder is not trusted.
Error handling request {
  jsonrpc: '2.0',
  id: 1,
  method: 'session/load',
  params: { sessionId: '00000000-0000-0000-0000-000000000000' }
} { code: -32000, message: 'Authentication required', data: undefined }
{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"Authentication required","data":{"acpxCode":"RUNTIME","detailCode":"AUTH_REQUIRED","origin":"cli","sessionId":"unknown"}}}`
)

// TestEnsureErrorDetail pins the extraction issue #1411 exists for: before it,
// every reviewed issue escalated on `ensureSession failed: … exit status 1:
// Internal error` and nothing else, because acpx's text format prints only the
// JSON-RPC error's `message` and gemini flattens every unexpected handler
// exception to exactly that string.
func TestEnsureErrorDetail(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want string // substrings the extracted detail must contain
		not  string // a substring it must NOT contain ("" to skip)
	}{
		{
			name: "gemini flattens an exception to Internal error with the cause in data.details",
			// The shape @google/gemini-cli's ACP layer produces for a handler
			// exception whose message is not itself JSON:
			// RequestError.internalError({details: err.message}).
			out:  `{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"Internal error","data":{"details":"ENOENT: no such file or directory, mkdir '/home/agent/.gemini/tmp'"}}}`,
			want: "ENOENT: no such file or directory",
			not:  "acpxCode",
		},
		{
			name: "the message alone when data carries only acpx routing metadata",
			out:  realModelRejected,
			want: "Cannot apply --model",
		},
		{
			name: "a detailCode is kept — it is the only machine-readable class on offer",
			out:  realAuthRequired,
			want: "detailCode=AUTH_REQUIRED",
		},
		{
			name: "the LAST error line wins, not the first",
			out: `{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"first","data":{"details":"earlier"}}}` + "\n" +
				`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"second","data":{"details":"later"}}}`,
			want: "later",
			not:  "earlier",
		},
		{
			name: "trailing acpx chatter after the error line does not hide it",
			out: `{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"Internal error","data":{"details":"boom"}}}` + "\n" +
				"[acpx] agent: gemini\n[acpx] cwd: /work\n",
			want: "boom",
		},
		{
			name: "a data member that is a JSON scalar is rendered, not dropped",
			out:  `{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"Internal error","data":7}}`,
			want: "Internal error: 7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ensureErrorDetail([]byte(tc.out))
			if !strings.Contains(got, tc.want) {
				t.Errorf("ensureErrorDetail = %q, want it to contain %q", got, tc.want)
			}
			if tc.not != "" && strings.Contains(got, tc.not) {
				t.Errorf("ensureErrorDetail = %q, must not contain %q", got, tc.not)
			}
		})
	}
}

// Output with no JSON-RPC error line must degrade to "no detail available" so
// ensureSession falls back to pasting acpx's raw output — exactly what it did
// before this change. Silently returning a half-parsed line would be worse than
// the old behaviour.
func TestEnsureErrorDetailDegradesWithoutAJSONError(t *testing.T) {
	for _, out := range []string{
		"",
		"bash: acpx: command not found\n",
		"[acpx] spawning agent: gemini --acp\n[acpx] initialized protocol version 1\n",
		// A success event is JSON but carries no `error` member.
		`{"action":"session_ensured","created":true,"name":"s"}`,
		// Truncated JSON (the process was killed mid-write).
		`{"jsonrpc":"2.0","error":{"code":-32603,"mess`,
	} {
		if got := ensureErrorDetail([]byte(out)); got != "" {
			t.Errorf("ensureErrorDetail(%q) = %q, want \"\"", out, got)
		}
	}
}

// The detail is capped so it can be quoted into a forge comment, and the cap
// must not be the only copy: an operator needs the whole --verbose dump to
// identify a flattened "Internal error", so writePreflightFailure puts it on the
// run's stderr page under preflightDetailHeader.
func TestEnsureErrorDetailIsCappedAndTheFullOutputIsPreserved(t *testing.T) {
	long := strings.Repeat("x", 4000)
	detail := ensureErrorDetail([]byte(`{"jsonrpc":"2.0","error":{"code":-32603,"message":"Internal error","data":{"details":"` + long + `"}}}`))
	if n := len([]rune(detail)); n > ensureSessionDetailMax+1 {
		t.Errorf("detail is %d runes, want <= %d (+1 for the ellipsis)", n, ensureSessionDetailMax)
	}
	if !strings.HasSuffix(detail, "…") {
		t.Errorf("a truncated detail must say so; got %q", detail[max(0, len(detail)-40):])
	}

	runDir := t.TempDir()
	cause := &testCause{msg: "agent \"gemini\": ensureSession failed: " + detail}
	if err := writePreflightFailure(runDir, EnsureSessionErrorKind, cause, "[acpx] spawning agent: gemini --acp\n"+long); err != nil {
		t.Fatal(err)
	}
	stderr, err := os.ReadFile(filepath.Join(runDir, StderrFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stderr), preflightDetailHeader) {
		t.Errorf("stderr does not carry %q:\n%s", preflightDetailHeader, stderr)
	}
	if !strings.Contains(string(stderr), long) {
		t.Error("stderr lost the untruncated agent output — the cause can no longer be identified")
	}
	// output.json's error.message is what the escalation/park comment quotes, so
	// the dump must NOT be in it.
	out, err := os.ReadFile(filepath.Join(runDir, OutputFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), long) {
		t.Error("output.json carries the full --verbose dump; it would be pasted verbatim into a forge comment")
	}
}
