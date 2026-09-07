package agent

import (
	"strings"
	"testing"
	"time"
)

// TestRateLimitLine covers the stderr-side quota scanner added for issue #792.
// It must find a real Anthropic quota line inside a multi-line stderr tail and
// must stay silent on everything else — a false positive parks the whole fleet
// on a healthy quota, which is the mistake the auth classifier made in #801.
func TestRateLimitLine(t *testing.T) {
	now := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "quota line among acpx noise",
			in: "[acpx] starting session\n" +
				"[acpx] session agentloop-agentloop-issue-787 (b3b30f91) · /data · agent starting\n" +
				"You've hit your limit · resets 9am (UTC)\n",
			want: "You've hit your limit · resets 9am (UTC)",
		},
		{
			name: "dated weekly reset",
			in:   "claude: weekly limit reached · resets Aug 24, 3pm (UTC)",
			want: "claude: weekly limit reached · resets Aug 24, 3pm (UTC)",
		},
		{
			name: "first matching line wins",
			in:   "noise\nresets 9am (UTC)\nresets 11am (UTC)\n",
			want: "resets 9am (UTC)",
		},
		{
			name: "empty input",
			in:   "",
			want: "",
		},
		// A bare mention of a rate limit is NOT enough: the agent CLIs print
		// quota wording in help text and progress chatter, and every genuine
		// Anthropic quota error carries the reset tail.
		{
			name: "rate-limit wording without a reset",
			in:   "warning: you are approaching your rate limit\n429 too many requests\n",
			want: "",
		},
		{
			name: "unresolvable zone abbreviation",
			in:   "You've hit your limit · resets 9am (PST)",
			want: "",
		},
		{
			name: "the acpx session banner alone",
			in:   "[acpx] session agentloop-issue-1 (uuid) · /data · agent starting\n",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RateLimitLine(tc.in, now); got != tc.want {
				t.Errorf("RateLimitLine() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRateLimited pins the classifier the agent-fallback decision uses: the
// parsed result first, the stderr tail second. The stderr arm is the whole
// point of #792 — acpx reports a session that failed to start as an opaque
// wrapper and leaves the quota error on stderr, so a result-only check does not
// fall back to the configured backup agent.
func TestRateLimited(t *testing.T) {
	now := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)
	const wrapper = "Session queue owner failed to start for session b3b30f91"

	cases := []struct {
		name   string
		res    Result
		stderr string
		want   bool
	}{
		{
			name: "errorKind on the result",
			res:  Result{ErrorMessage: "Internal error", ErrorKind: "rate_limit"},
			want: true,
		},
		{
			name: "reset text on the result",
			res:  Result{ErrorMessage: "You've hit your limit · resets 9am (UTC)"},
			want: true,
		},
		{
			name:   "startup wrapper with the quota on stderr",
			res:    Result{ErrorMessage: wrapper},
			stderr: "[acpx] starting session\nYou've hit your limit · resets 9am (UTC)\n",
			want:   true,
		},
		{
			name:   "result-less crash with the quota on stderr",
			res:    Result{Crashed: true},
			stderr: "You've hit your limit · resets 9am (UTC)\n",
			want:   true,
		},
		{
			name:   "startup wrapper with no quota anywhere",
			res:    Result{ErrorMessage: wrapper},
			stderr: "[acpx] starting session\nEACCES: permission denied, mkdir '/home/agent/.acpx/queues'\n",
			want:   false,
		},
		{
			name:   "a genuine tool failure is not a quota hit",
			res:    Result{ErrorMessage: "tool 'bash' exited with status 2"},
			stderr: "make: *** [check] Error 2\n",
			want:   false,
		},
		// The gate that keeps the stderr scan honest: an agent that hit a
		// per-request 429, printed the quota line, retried past it and failed
		// twenty minutes later on something substantive still has that stale
		// line in the tail. Reading it would fall back to a backup agent — and,
		// on the loop side, park the whole fleet — over a wall that is no
		// longer there.
		{
			name:   "a stale quota line behind a substantive error is ignored",
			res:    Result{ErrorMessage: "tool 'bash' exited with status 2"},
			stderr: "You've hit your limit · resets 9am (UTC)\nretrying...\nmake: *** [check] Error 2\n",
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rateLimited(tc.res, tc.stderr, now); got != tc.want {
				t.Errorf("rateLimited() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestTailBufferKeepsTrailingBytes pins the bound on the in-memory stderr copy:
// it must keep the END of the stream (where the error lands) and never grow
// past stderrTailCap however chatty the agent is.
func TestTailBufferKeepsTrailingBytes(t *testing.T) {
	var b tailBuffer
	if _, err := b.Write([]byte("head\n")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "head\n" {
		t.Fatalf("String() = %q, want %q", got, "head\n")
	}

	if _, err := b.Write([]byte(strings.Repeat("x", stderrTailCap))); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("\nresets 9am (UTC)")); err != nil {
		t.Fatal(err)
	}

	got := b.String()
	if len(got) != stderrTailCap {
		t.Errorf("len(String()) = %d, want %d", len(got), stderrTailCap)
	}
	if !strings.HasSuffix(got, "\nresets 9am (UTC)") {
		t.Errorf("tail buffer dropped the end of the stream: %q", got[max(0, len(got)-40):])
	}
	if strings.Contains(got, "head") {
		t.Error("tail buffer kept the head of an over-long stream instead of the tail")
	}
}

// TestCauseOnlyOnStderr pins the gate every stderr-consulting classifier runs
// first: only a result that admits it knows nothing — acpx's queue-owner
// startup wrapper, or no message at all — may have its cause looked up on
// stderr. Anything with a substantive message keeps its own diagnosis.
func TestCauseOnlyOnStderr(t *testing.T) {
	cases := []struct {
		name string
		res  Result
		want bool
	}{
		{"no error message at all", Result{}, true},
		{"result-less crash", Result{Crashed: true}, true},
		{"the queue-owner startup wrapper", Result{ErrorMessage: "Session queue owner failed to start for session b3b30f91"}, true},
		{"a substantive tool failure", Result{ErrorMessage: "tool 'bash' exited with status 2"}, false},
		{"a quota error of its own", Result{ErrorMessage: "You've hit your limit · resets 9am (UTC)"}, false},
		{"a 401", Result{ErrorMessage: "Failed to authenticate. API Error: 401"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CauseOnlyOnStderr(tc.res); got != tc.want {
				t.Errorf("CauseOnlyOnStderr() = %v, want %v", got, tc.want)
			}
		})
	}
}
