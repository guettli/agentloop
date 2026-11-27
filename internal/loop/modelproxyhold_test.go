package loop

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/modelproxy"
)

const (
	proxyAuthOutput = `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: API Error: 401 ` +
		modelproxy.ProviderAuthMarker + ` (openrouter.ai answered 401)","data":{"errorKind":"authentication_failed"}}}` + "\n"
	proxyCreditOutput = `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: API Error: 402 ` +
		modelproxy.ProviderCreditMarker + ` (openrouter.ai answered 402)","data":{"errorKind":"unknown"}}}` + "\n"
	// plainAuthOutput is a 401 without the proxy's marker.
	plainAuthOutput = `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: Failed to authenticate. API Error: 401 Invalid authentication credentials"}}` + "\n"
)

// proxyRun dispatches issue 1 (in process) and finishes it with output.
func proxyRun(t *testing.T, f *fakeTracker, r *Runner, output string) {
	t.Helper()
	if err := f.SetLabels(context.Background(), 1, []string{"loop/plan-in-process"}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(r.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(output), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// proxyRunner is a runner whose workers all use the model proxy, with a
// valid Claude credential on disk that the proxy runs do not use.
func proxyRunner(t *testing.T, fleet bool) (*fakeTracker, *Runner, *recordedNotifier, *time.Time) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(modelproxy.APIKeyEnv, "sk-first")
	writeCreds(t, home, "fine-token", now().Add(400*time.Hour))
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.ModelProxy = fleet
	n := &recordedNotifier{}
	r.Notifier = n
	return f, r, n, setStuckNow(r, now())
}

// TestModelProxyHoldOnProviderRefusal is the regression of #1591: a provider
// 401 on a proxy fleet parks the loop in a model-proxy hold, not the Claude
// auth hold. The issue is not escalated, the comment does not ask to
// reconnect Claude, and backstop re-arms stay quiet.
func TestModelProxyHoldOnProviderRefusal(t *testing.T) {
	f, r, n, clk := proxyRunner(t, true)
	for range 3 {
		proxyRun(t, f, r, proxyAuthOutput)
		*clk = clk.Add(authHoldBackstop + 5*time.Minute)
	}
	*clk = clk.Add(-(authHoldBackstop + 5*time.Minute))

	cd, err := r.readCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if cd.Reason != cooldownReasonModelProxy || cd.Kind != modelProxyKindAuth || cd.Mode != agent.ClaudeCredentialModeModelProxy {
		t.Fatalf("cooldown = %+v, want a model-proxy auth hold", cd)
	}
	if cd.Creds != modelproxy.KeyFingerprint("sk-first") {
		t.Errorf("cooldown episode %q, want the key's fingerprint", cd.Creds)
	}
	if labels := labelsOf(f, 1); !slices.Contains(labels, "loop/plan") || slices.Contains(labels, "NeedSupervisor") {
		t.Errorf("labels %v, want the issue back at loop/plan without escalation", labels)
	}
	if got := len(f.comments[1]); got != 1 {
		t.Fatalf("got %d comments across backstop re-arms, want 1: %v", got, f.comments[1])
	}
	if c := f.comments[1][0]; strings.Contains(c, "Claude subscription") || !strings.Contains(c, "MODEL_PROXY_API_KEY") {
		t.Errorf("comment %q: want the model-proxy remediation, not the Claude one", c)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Errorf("got %d notifications, want 1", got)
	}
	if chip := renderCooldownChip(r.effectiveCooldown(context.Background())); !strings.Contains(chip, "refused the daemon's API key") {
		t.Errorf("chip %q", chip)
	}
}

// TestModelProxyHoldReleasesOnlyOnKeyChange: a restart with the same key
// (a fresh Runner on the same cooldown file) keeps the hold; a changed key
// releases it on the next read.
func TestModelProxyHoldReleasesOnlyOnKeyChange(t *testing.T) {
	f, r, _, _ := proxyRunner(t, true)
	proxyRun(t, f, r, proxyAuthOutput)

	restarted := newRunner(t, f, "")
	restarted.IssuesDir = r.IssuesDir
	restarted.Now = r.Now
	if until, err := restarted.getCooldown(); err != nil || until.IsZero() {
		t.Fatalf("after a same-key restart: until %v err %v, want the hold kept", until, err)
	}
	// A Claude reconnect is not a release signal.
	writeCreds(t, os.Getenv("HOME"), "new-claude-token", now().Add(400*time.Hour))
	if until, _ := restarted.getCooldown(); until.IsZero() {
		t.Fatal("a Claude reconnect released the model-proxy hold")
	}
	t.Setenv(modelproxy.APIKeyEnv, "sk-second")
	if until, err := restarted.getCooldown(); err != nil || !until.IsZero() {
		t.Fatalf("after a key change: until %v err %v, want released", until, err)
	}
	if _, err := os.Stat(restarted.cooldownPath()); !os.IsNotExist(err) {
		t.Errorf("cooldown file still there after release: %v", err)
	}
}

// TestModelProxyCreditHold: a 402 parks the loop with the credit kind.
func TestModelProxyCreditHold(t *testing.T) {
	f, r, _, _ := proxyRunner(t, true)
	proxyRun(t, f, r, proxyCreditOutput)
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if cd.Reason != cooldownReasonModelProxy || cd.Kind != modelProxyKindCredit {
		t.Fatalf("cooldown = %+v, want a model-proxy credit hold", cd)
	}
	if chip := renderCooldownChip(r.effectiveCooldown(context.Background())); !strings.Contains(chip, "no credit") {
		t.Errorf("chip %q", chip)
	}
	if !strings.Contains(cooldownSkipReason(cd), "no credit") {
		t.Errorf("skip reason %q", cooldownSkipReason(cd))
	}
}

// TestModelProxyFleetPlain401: on a proxy fleet a 401 without the marker
// still never arms the Claude auth hold.
func TestModelProxyFleetPlain401(t *testing.T) {
	f, r, _, _ := proxyRunner(t, true)
	proxyRun(t, f, r, plainAuthOutput)
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if cd.Reason != cooldownReasonModelProxy {
		t.Fatalf("cooldown = %+v, want a model-proxy hold", cd)
	}
}

// TestModelProxyOptInRefusal: a loop that only opted in through an -env
// Secret (no fleet flag) does not park, and does not arm the Claude hold
// either; the run fails as itself with the classified kind.
func TestModelProxyOptInRefusal(t *testing.T) {
	f, r, _, _ := proxyRunner(t, false)
	proxyRun(t, f, r, proxyAuthOutput)
	cd, err := r.readCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if cd.Reason != "" {
		t.Fatalf("cooldown = %+v, want none", cd)
	}
	for _, c := range f.comments[1] {
		if strings.Contains(c, "Claude subscription") {
			t.Errorf("comment %q asks to reconnect Claude", c)
		}
	}
	// The run failed as itself, classified.
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v %v", ok, err)
	}
	stats, err := os.ReadFile(filepath.Join(runDir, "run-stats.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stats), `"model_proxy_auth"`) {
		t.Errorf("run-stats.json %s, want errorKind model_proxy_auth", stats)
	}
}

func TestComputeErrorKindModelProxy(t *testing.T) {
	for msg, want := range map[string]string{
		"API Error: 402 " + modelproxy.ProviderCreditMarker: "insufficient_credits",
		"API Error: 401 " + modelproxy.ProviderAuthMarker:   "model_proxy_auth",
	} {
		if got := computeErrorKind(agent.Result{ErrorMessage: msg, ErrorKind: "unknown"}, false); got != want {
			t.Errorf("computeErrorKind(%q) = %q, want %q", msg, got, want)
		}
	}
}

// TestModelProxyMarkerInStderr: a marker that only reached the stderr tail
// still parks a proxy fleet.
func TestModelProxyMarkerInStderr(t *testing.T) {
	f, r, _, _ := proxyRunner(t, true)
	runDir, err := r.store(1).CreateRun(r.now())
	if err != nil {
		t.Fatal(err)
	}
	stderr := "[acpx] session x · unknown · Internal error: API Error: 402 " + modelproxy.ProviderCreditMarker + " (openrouter.ai answered 402)\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}
	kind, detail, ok := r.modelProxyFailure(agent.Result{ErrorMessage: "Session queue owner failed to start"}, runDir)
	if !ok || kind != modelProxyKindCredit || !strings.Contains(detail, modelproxy.ProviderCreditMarker) {
		t.Fatalf("modelProxyFailure = %q %q %v, want the credit kind from stderr", kind, detail, ok)
	}
	_ = f
}

// TestModelProxyFleetFallbackIsNarrow: on a proxy fleet, the proxy's own
// worker-token refusal and a stray "402" in a message are not a key problem:
// no model-proxy hold, and no Claude hold either.
func TestModelProxyFleetFallbackIsNarrow(t *testing.T) {
	for name, msg := range map[string]string{
		"own token refusal": "Failed to authenticate. API Error: 401 " + modelproxy.InvalidWorkerTokenMessage,
		"stray 402":         "build step 402 of 900 failed",
	} {
		t.Run(name, func(t *testing.T) {
			f, r, _, _ := proxyRunner(t, true)
			out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: ` + msg + `"}}` + "\n"
			proxyRun(t, f, r, out)
			cd, err := r.readCooldown()
			if err != nil {
				t.Fatal(err)
			}
			if cd.Reason != "" {
				t.Fatalf("cooldown = %+v, want none", cd)
			}
			for _, c := range f.comments[1] {
				if strings.Contains(c, "Claude subscription") || strings.Contains(c, "MODEL_PROXY_API_KEY") {
					t.Errorf("comment %q: want an ordinary run failure", c)
				}
			}
		})
	}
}
