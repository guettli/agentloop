package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// Mode-awareness of the Claude credential, loop side (issue #1352). Two things
// are pinned here: the credential mode reaches the run-outcome record on every
// run, and the escalation copy an operator is handed names the flow the fleet is
// actually using.
//
// The second one is not cosmetic. In setup-token mode `claude auth login`
// rewrites .credentials.json, which a live CLAUDE_CODE_OAUTH_TOKEN outranks, so
// an operator who followed the OAuth copy would complete the whole reconnect
// flow and still be parked, with nothing saying why — the same defect class
// issue #1424 fixed for the hold copy.

// writeSetupTokenForLoop stores a managed setup-token under home.
func writeSetupTokenForLoop(t *testing.T, home, token string, expiresAt time.Time) {
	t.Helper()
	rec, err := agent.NewClaudeSetupToken(token, now(), expiresAt, agent.ClaudeSetupTokenSourceOperator)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.WriteClaudeSetupToken(home, rec); err != nil {
		t.Fatal(err)
	}
}

// TestRunOutcomeRecordsCredentialMode is the logging requirement that makes two
// credential paths tolerable at all: every run outcome says which credential
// the run used, so a failing run's provider is answerable from the logs after
// the fact instead of being reconstructed from what happened to be on disk
// later.
func TestRunOutcomeRecordsCredentialMode(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, home string)
		want  string
	}{{
		name: "the subscription session",
		setup: func(t *testing.T, home string) {
			writeCreds(t, home, "session-token", now().Add(4*time.Hour))
		},
		want: agent.ClaudeCredentialModeOAuth,
	}, {
		name: "an agentloop-managed setup-token",
		setup: func(t *testing.T, home string) {
			writeSetupTokenForLoop(t, home, "sk-ant-oat01-managed", now().Add(300*24*time.Hour))
		},
		want: agent.ClaudeCredentialModeSetupToken,
	}, {
		name: "an operator-supplied environment credential",
		setup: func(t *testing.T, home string) {
			// Present on disk AND overridden in the environment: the env
			// credential is the one Claude Code would use, so that is what the
			// record must name.
			writeCreds(t, home, "session-token", now().Add(4*time.Hour))
			t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api03-operator")
		},
		want: agent.ClaudeCredentialModeOperatorEnv,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origHome := os.Getenv("HOME")
			defer func() { _ = os.Setenv("HOME", origHome) }()
			home := t.TempDir()
			_ = os.Setenv("HOME", home)
			// The other override variables must be empty, or a value from the
			// developer's shell would decide the mode instead of the test.
			for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_BASE_URL"} {
				t.Setenv(k, "")
			}
			tc.setup(t, home)

			f := newFake()
			f.add(1, "guettli", "open", "loop/plan-in-process")
			r := newRunner(t, f, "")
			r.stats = newTickStats()
			if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
				t.Fatal(err)
			}
			runDir, err := r.store(1).CreateRun(now())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile),
				[]byte(successOutput("Done.")), 0o644); err != nil {
				t.Fatal(err)
			}

			logs := captureLoopLogs(t, func() {
				if err := r.finishOne(context.Background(), planPrompt(), *f.issues[1]); err != nil {
					t.Fatalf("finishOne: %v", err)
				}
			})

			line := runOutcomeLine(t, logs)
			if got := line["claudeCredentialMode"]; got != tc.want {
				t.Errorf("claudeCredentialMode = %v, want %q — in: %s", got, tc.want, logs)
			}
		})
	}
}

// runOutcomeLine returns the decoded "run outcome" record from captured logs.
func runOutcomeLine(t *testing.T, logs string) map[string]any {
	t.Helper()
	for _, l := range strings.Split(logs, "\n") {
		if !strings.Contains(l, `"run outcome"`) {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("decode %q: %v", l, err)
		}
		return rec
	}
	t.Fatalf("no \"run outcome\" record in: %s", logs)
	return nil
}

// TestAuthHoldRemediationIsModeAware pins both renderings of the escalation
// copy: the loud log line the hold arms with, and the per-loop skip reason the
// Web UI shows. In setup-token mode both must name a rotation; in OAuth mode
// both must keep the reconnect copy unchanged.
func TestAuthHoldRemediationIsModeAware(t *testing.T) {
	until := time.Date(2026, 10, 2, 18, 0, 0, 0, time.UTC)

	t.Run("setup-token mode names the rotation", func(t *testing.T) {
		hold := authHoldRemediation(agent.ClaudeCredentialModeSetupToken)
		skip := cooldownSkipReason(cooldownFile{
			Until:  until,
			Reason: cooldownReasonAuth,
			Detail: "the token was rejected",
			Mode:   agent.ClaudeCredentialModeSetupToken,
		})
		for _, copy := range map[string]string{"hold log": hold, "skip reason": skip} {
			if !strings.Contains(copy, "setup-token") {
				t.Errorf("does not name the setup-token: %s", copy)
			}
			if !strings.Contains(strings.ToLower(copy), "rotate") {
				t.Errorf("does not name a rotation: %s", copy)
			}
			// The whole point: it must NOT send the operator through the
			// reconnect flow, which cannot clear a hold in this mode.
			if strings.Contains(copy, "claude auth login") {
				t.Errorf("sends the operator through a flow the fleet is not using: %s", copy)
			}
		}
		// The skip reason still has to carry the cause and the backstop.
		for _, want := range []string{"auth hold", "the token was rejected", until.Format(time.RFC3339)} {
			if !strings.Contains(skip, want) {
				t.Errorf("skip reason missing %q: %s", want, skip)
			}
		}
	})

	t.Run("oauth mode is unchanged", func(t *testing.T) {
		// Both the explicit mode and the empty one a cooldown written before
		// issue #1352 carries: the only mode that existed then was OAuth, so an
		// old record must keep reading as one.
		for _, mode := range []string{agent.ClaudeCredentialModeOAuth, ""} {
			hold := authHoldRemediation(mode)
			skip := cooldownSkipReason(cooldownFile{Until: until, Reason: cooldownReasonAuth, Mode: mode})
			for _, copy := range []string{hold, skip} {
				if !strings.Contains(copy, "claude auth login --claudeai") {
					t.Errorf("mode %q lost the reconnect copy: %s", mode, copy)
				}
				if strings.Contains(strings.ToLower(copy), "rotate") {
					t.Errorf("mode %q offers a rotation that does not apply: %s", mode, copy)
				}
			}
		}
	})

	t.Run("an unknown mode falls back to the reconnect copy", func(t *testing.T) {
		// A mode from a future version must not produce copy with no action in
		// it at all; the documented default path is the safe fallback.
		if got := authHoldRemediation("something-new"); !strings.Contains(got, "Reconnect Claude") {
			t.Errorf("unknown mode = %q", got)
		}
	})
}

// TestSetAuthCooldownRecordsMode pins that the mode is captured when the hold is
// ARMED and persisted, rather than re-derived when the skip reason is rendered.
// The mode at arm time is the one the operator has to act on, and it stays the
// honest answer even if someone switched modes since.
func TestSetAuthCooldownRecordsMode(t *testing.T) {
	origHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", origHome) }()
	home := t.TempDir()
	_ = os.Setenv("HOME", home)
	writeSetupTokenForLoop(t, home, "sk-ant-oat01-managed", now().Add(300*24*time.Hour))

	f := newFake()
	r := newRunner(t, f, "")
	if err := r.setAuthCooldown(now().Add(30*time.Minute), "rejected", agent.ClaudeCredentialModeSetupToken); err != nil {
		t.Fatal(err)
	}
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatalf("readCooldown: %v", err)
	}
	if cd.Mode != agent.ClaudeCredentialModeSetupToken {
		t.Errorf("Mode = %q, want setup-token", cd.Mode)
	}
	// The fingerprint must be the TOKEN's, so re-minting releases the hold on
	// the next tick instead of waiting out the 30-minute backstop — and the raw
	// token must not be in the state file.
	if cd.Creds == "" {
		t.Error("no credential fingerprint recorded; a re-mint could not release the hold")
	}
	if strings.Contains(cd.Creds, "sk-ant-oat01") {
		t.Errorf("the raw token reached the cooldown state file: %q", cd.Creds)
	}

	// Re-minting a different token releases the hold.
	writeSetupTokenForLoop(t, home, "sk-ant-oat01-rotated", now().Add(360*24*time.Hour))
	if !agent.AuthHoldReleased(home, now(), cd.Creds) {
		t.Error("a rotated token must release the hold")
	}
}
