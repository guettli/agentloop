package loop

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	forges "github.com/git-pkgs/forge"
	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/modelproxy"
)

// cooldownReasonModelProxy marks a cooldown armed because the model provider
// refused the daemon's MODEL_PROXY_API_KEY, or reports no credit for it
// (#1591). It is not a Claude auth hold: the Claude credential file has
// nothing to do with it, and reconnecting Claude does not release it.
//
// The hold releases when the key in the leader's environment changes, or
// after authHoldBackstop. The daemon reads the key at start, so a changed key
// means the Secret changed and the leader restarted. A restart that keeps the
// key does not release it: the next run would fail the same way.
const cooldownReasonModelProxy = "model-proxy"

// Kinds of a model-proxy hold (cooldownFile.Kind).
const (
	modelProxyKindAuth   = "provider-auth"
	modelProxyKindCredit = "provider-credit"
)

// modelProxyNotifiedKey is the per-issue store key holding the hold episode
// the issue was last told about, so a backstop re-arm stays quiet.
const modelProxyNotifiedKey = "model-proxy-notified"

// modelProxyEpisode identifies the key a model-proxy hold is about.
func modelProxyEpisode() string {
	return modelproxy.KeyFingerprint(os.Getenv(modelproxy.APIKeyEnv))
}

// modelProxyHoldReleased reports whether the model-proxy hold in cd is over
// because the key changed.
func modelProxyHoldReleased(cd cooldownFile) bool {
	return cd.Reason == cooldownReasonModelProxy && cd.Creds != modelProxyEpisode()
}

// modelProxyFailure reports whether a failed run failed because the model
// provider refused the daemon's key (kind modelProxyKindAuth) or reports no
// credit (modelProxyKindCredit), and the message to quote.
//
// The proxy's marker in the error or the stderr tail is the signal; it works
// for a loop that got the proxy from an -env Secret too. When every worker
// uses the proxy (r.ModelProxy), an auth failure or a 402 without a marker
// counts as well, except the proxy's own refusal of a worker token: that is
// one run's problem, not the key's.
func (r *Runner) modelProxyFailure(res agent.Result, runDir string) (kind, detail string, ok bool) {
	stderr, _ := stderrTailText(runDir)
	for _, m := range []struct{ marker, kind string }{
		{modelproxy.ProviderCreditMarker, modelProxyKindCredit},
		{modelproxy.ProviderAuthMarker, modelProxyKindAuth},
	} {
		if strings.Contains(res.ErrorMessage, m.marker) {
			return m.kind, res.ErrorMessage, true
		}
		if line := lineContaining(stderr, m.marker); line != "" {
			return m.kind, line, true
		}
	}
	if !r.ModelProxy {
		return "", "", false
	}
	// Narrower than agent.IsInsufficientCredits (and the insufficient_credits
	// ErrorKind ParseResult derives from it), which match a bare "402"
	// anywhere: a false hit here parks the whole loop. Claude Code reports a
	// provider 402 as "API Error: 402 …".
	if strings.Contains(res.ErrorMessage, "API Error: 402") {
		return modelProxyKindCredit, res.ErrorMessage, true
	}
	msg, isAuth := authFailure(res, runDir)
	if !isAuth || strings.Contains(msg, modelproxy.InvalidWorkerTokenMessage) || strings.Contains(msg, modelproxy.NoWorkerTokenMessage) {
		return "", "", false
	}
	return modelProxyKindAuth, msg, true
}

// lineContaining returns the first line of text that contains sub, trimmed.
func lineContaining(text, sub string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, sub) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// modelProxyErrorKind is the run's errorKind for a model-proxy failure.
func modelProxyErrorKind(kind string) string {
	if kind == modelProxyKindCredit {
		return "insufficient_credits"
	}
	return "model_proxy_auth"
}

// modelProxyRemediation is what the operator does about a model-proxy hold.
// It must not say "restart the daemon": a restart with the same key does not
// release the hold.
func modelProxyRemediation(kind string) string {
	if kind == modelProxyKindCredit {
		return "Top up the model provider account of MODEL_PROXY_API_KEY, or replace the key in agentloop-secrets. " +
			"The hold releases once the key in the leader's environment changes, or after the 30-minute backstop"
	}
	return "Replace MODEL_PROXY_API_KEY in agentloop-secrets with a key the model provider accepts. " +
		"The hold releases once the key in the leader's environment changes, or after the 30-minute backstop"
}

// handleModelProxyHold parks the loop after the model provider refused the
// daemon's key or reported no credit. Like the Claude auth hold, the key is
// shared by every run, so this is a fleet condition: the issue goes back to
// its input label without burning its restart budget, and one log line,
// one notification and one comment per issue mark each episode.
func (r *Runner) handleModelProxyHold(ctx context.Context, p *config.Prompt, issue forges.Issue, kind, detail string) error {
	cd, err := r.readCooldown()
	if err != nil {
		return err
	}
	episode := modelProxyEpisode()
	newHold := cd.Reason != cooldownReasonModelProxy || cd.Creds != episode || cd.Kind != kind
	errMsg := authHoldDetail(rateLimitAccountRE.ReplaceAllString(detail, ""))
	if err := r.writeCooldown(cooldownFile{
		Until:  r.now().Add(authHoldBackstop),
		Reason: cooldownReasonModelProxy,
		Creds:  episode,
		Detail: errMsg,
		Mode:   agent.ClaudeCredentialModeModelProxy,
		Kind:   kind,
	}); err != nil {
		return err
	}
	if newHold {
		slog.ErrorContext(ctx, "FLEET MODEL-PROXY HOLD ARMED — pausing dispatch until MODEL_PROXY_API_KEY works again",
			"component", "loop", "loop", r.Repo.Name, "kind", kind, "cause", errMsg,
			"remediation", modelProxyRemediation(kind))
	}
	_ = lock.Release(r.lockPath(issue.Number))
	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	r.cleanupKeepingQueue(issue.Number)
	uiLink := fmt.Sprintf("%s/issues/%s/%d", uiLinkBaseURL, r.Repo.Name, issue.Number)
	st := r.store(issue.Number)
	have, _, err := st.Get(modelProxyNotifiedKey)
	if err != nil {
		return err
	}
	notified := episode + ":" + kind
	if strings.TrimSpace(have) != notified {
		note := fmt.Sprintf("agentloop: %s (%s); pausing this loop. %s. See [AgentLoop UI](%s) for details.",
			modelProxyHoldTitle(kind), errMsg, modelProxyRemediation(kind), uiLink)
		if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
			return err
		}
		if err := st.Set(modelProxyNotifiedKey, notified); err != nil {
			return err
		}
	}
	if newHold && r.Notifier != nil {
		title := fmt.Sprintf("[%s] %s", r.Repo.Name, modelProxyHoldTitle(kind))
		body := fmt.Sprintf("%s on repo %s; every run is parked. %s.\n\n%s",
			modelProxyHoldTitle(kind), r.Repo.Name, modelProxyRemediation(kind), uiLink)
		if err := r.Notifier.Notify(ctx, title, body); err != nil {
			slog.ErrorContext(ctx, "model-proxy hold notify failed", "component", "loop", "err", err)
		}
	}
	r.stats.modelProxyHold++
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// modelProxyHoldTitle names the hold in comments and notifications.
func modelProxyHoldTitle(kind string) string {
	if kind == modelProxyKindCredit {
		return "the model provider reports no credit for MODEL_PROXY_API_KEY"
	}
	return "the model provider refused MODEL_PROXY_API_KEY"
}
