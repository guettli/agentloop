// Package webhook parses and verifies forge-delivered webhook requests.
//
// The package is intentionally narrow: it tells the caller (the Web UI) which
// forge sent the request, which canonical event happened, whether the HMAC
// signature is valid, and which repository the payload is for. The caller
// uses those facts to wake the tick loop — webhook.go never decides what to
// do with the event.
//
// Supported forges:
//
//   - GitHub:  HMAC-SHA256 over the raw body, header X-Hub-Signature-256
//     ("sha256=<hex>"); event header X-GitHub-Event.
//   - Gitea/Forgejo: HMAC-SHA256 over the raw body, header X-Gitea-Signature
//     ("<hex>"); event header X-Gitea-Event.
//   - GitLab: plain shared secret in X-Gitlab-Token (constant-time compare);
//     event header X-Gitlab-Event.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Provider identifies which forge sent the request. Unknown is returned when
// none of the recognised provider headers are present.
type Provider string

const (
	ProviderUnknown Provider = ""
	GitHub          Provider = "github"
	Gitea           Provider = "gitea"
	GitLab          Provider = "gitlab"
)

// EventPing is the canonical name agentloop uses for the "test delivery"
// event every forge sends when a hook is first configured. The caller
// answers 200 OK without waking the tick loop so the forge's "redeliver"
// button reports success.
const EventPing = "ping"

// EventPush is the canonical name for a branch push on every supported forge
// (GitHub and Gitea send "push"; GitLab's "Push Hook" normalizes to the same).
//
// It is deliberately NOT in relevantEvents: a push changes no issue's loop/*
// state, and on an active repo it is a firehose — exactly the delivery volume
// issue #616 cut to stop the shared REST quota being exhausted. So the default
// stays "drop it".
//
// The one caller that does want it is the repo-triggered-jobs scan (issue
// #1209), which keys off file content and therefore only ever changes on a
// push. That caller opts in per loop: the hook subscribes to push only when the
// loop enables the feature (see tracker.EnsureWebhook), and the receiver treats
// it as a wake only for such a loop (see webui.handleWebhook). Both sides are
// required — neither alone changes anything. Issue #1224.
const EventPush = "push"

// relevantEvents is the closed set of canonical event names that agentloop
// treats as worth waking the tick loop. Detect maps the per-provider event
// header to one of these (or "" for "ignore"). The set covers everything that
// can change an issue's loop/* state, the agent's PR, or its CI status —
// push/fork/watch and similar are silently dropped.
//
// For CI we wake on a single aggregated signal per forge — check_suite on
// GitHub and status elsewhere — and deliberately drop check_run and
// workflow_run (issue #616): they report the same head-SHA state as
// check_suite, check_run fires once per job per transition, and the wake only
// triggers a tick that re-reads the real CI status anyway. ResourceKeys still
// parses check_run/workflow_run bodies so re-enabling them is a one-line change.
var relevantEvents = map[string]bool{
	"issues":        true, // GH+Gitea: labeled/unlabeled/edited
	"issue_comment": true, // GH+Gitea: comment created/edited
	"pull_request":  true, // GH+Gitea: opened/synced/labeled/closed/merged
	"check_suite":   true, // GH: aggregated CI status (the one CI signal we keep)
	"status":        true, // GH+Gitea: legacy commit status
	"issue":         true, // GitLab Issue Hook (canonical)
	"note":          true, // GitLab Note Hook (canonical)
	"merge_request": true, // GitLab MR Hook (canonical)
	"pipeline":      true, // GitLab Pipeline Hook (canonical)

	// GH: a submitted review and an inline review comment. Neither is an
	// issue_comment, so without these a "Request changes" review woke nothing
	// (issue #1432).
	"pull_request_review":         true,
	"pull_request_review_comment": true,
}

// Event is the result of classifying an incoming webhook request.
type Event struct {
	Provider Provider
	// Name is the canonical event name (lower-case, snake-case). EventPing for
	// pings, "" for an event the caller should ignore (HTTP 204).
	Name string
	// Relevant is true when the caller should wake the tick loop. False for
	// pings and for ignored events.
	Relevant bool
}

// Detect inspects the incoming request's headers and returns the provider plus
// the canonical event classification. The body is not read.
func Detect(r *http.Request) Event {
	if v := r.Header.Get("X-GitHub-Event"); v != "" {
		return classify(GitHub, strings.ToLower(strings.TrimSpace(v)))
	}
	if v := r.Header.Get("X-Gitea-Event"); v != "" {
		return classify(Gitea, strings.ToLower(strings.TrimSpace(v)))
	}
	if v := r.Header.Get("X-Gitlab-Event"); v != "" {
		return classify(GitLab, normalizeGitLabEvent(v))
	}
	return Event{Provider: ProviderUnknown}
}

// normalizeGitLabEvent maps GitLab's "Issue Hook" / "Merge Request Hook" style
// header values to canonical snake_case names so the relevant-set check is
// provider-agnostic.
func normalizeGitLabEvent(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	v = strings.TrimSuffix(v, " hook")
	v = strings.ReplaceAll(v, " ", "_")
	return v
}

func classify(p Provider, name string) Event {
	if name == EventPing {
		return Event{Provider: p, Name: EventPing}
	}
	if relevantEvents[name] {
		return Event{Provider: p, Name: name, Relevant: true}
	}
	return Event{Provider: p, Name: name}
}

// ErrNoSignature is returned when the request lacks the provider's signature
// header. The caller turns this into HTTP 401.
var ErrNoSignature = errors.New("webhook: missing signature header")

// ErrBadSignature is returned when the signature header is present but does
// not match the computed digest (or, for GitLab, the configured token). The
// caller turns this into HTTP 401.
var ErrBadSignature = errors.New("webhook: signature mismatch")

// Verify checks that the request was signed with secret. body is the exact
// bytes that were used to compute the signature (the caller is responsible for
// reading them with io.ReadAll before calling Verify).
//
// Returns ErrNoSignature when the header is missing, ErrBadSignature when it is
// present but wrong, and a wrapped error for malformed values (non-hex digest,
// etc.).
func Verify(p Provider, secret string, body []byte, r *http.Request) error {
	if secret == "" {
		// An empty secret would make every HMAC valid; the caller is supposed
		// to gate on this before reaching Verify, but defence in depth never
		// hurts.
		return ErrBadSignature
	}
	switch p {
	case GitHub:
		return verifyHMACHex(secret, body, r.Header.Get("X-Hub-Signature-256"), "sha256=")
	case Gitea:
		return verifyHMACHex(secret, body, r.Header.Get("X-Gitea-Signature"), "")
	case GitLab:
		got := r.Header.Get("X-Gitlab-Token")
		if got == "" {
			return ErrNoSignature
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
			return ErrBadSignature
		}
		return nil
	default:
		return fmt.Errorf("webhook: unsupported provider %q", p)
	}
}

// verifyHMACHex compares a hex-encoded HMAC-SHA256 header (optionally
// prefixed with "sha256=") against the digest of body keyed by secret.
func verifyHMACHex(secret string, body []byte, header, prefix string) error {
	if header == "" {
		return ErrNoSignature
	}
	if prefix != "" {
		if !strings.HasPrefix(header, prefix) {
			return ErrBadSignature
		}
		header = strings.TrimPrefix(header, prefix)
	}
	got, err := hex.DecodeString(header)
	if err != nil {
		return fmt.Errorf("webhook: malformed signature: %w", err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return ErrBadSignature
	}
	return nil
}

// RepoFullName extracts the repository identifier ("owner/repo") from a parsed
// webhook payload. The exact field differs across forges:
//
//   - GitHub / Gitea:  repository.full_name
//   - GitLab:          project.path_with_namespace
//
// Returns "" when the payload does not carry a repository (some events do
// not). A non-empty result lets the caller refuse webhooks aimed at the wrong
// loop (HTTP 400) without trusting only the URL path component.
func RepoFullName(p Provider, body []byte) (string, error) {
	var payload struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Project struct {
			PathWithNamespace string `json:"path_with_namespace"`
		} `json:"project"`
	}
	if len(body) == 0 {
		return "", nil
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("webhook: parse payload: %w", err)
	}
	switch p {
	case GitLab:
		return payload.Project.PathWithNamespace, nil
	default:
		return payload.Repository.FullName, nil
	}
}

// PushBranch returns the branch a push delivery targets, or ("", false) when
// the payload names no branch — a tag push, a non-branch ref, or a body that
// does not parse.
//
// GitHub, Gitea/Forgejo and GitLab all carry the fully-qualified ref in a
// top-level "ref", so one shape covers every supported forge.
//
// The caller needs this because repo-triggered jobs can only ever see one
// branch: the scan resolves the loop's HeadBranch out of the clone cache, so a
// push to any other ref cannot change what it finds. Waking a tick for one
// would be pure cost — and on a loop whose agents push to their own issue
// branches, that is most pushes.
func PushBranch(body []byte) (string, bool) {
	if len(body) == 0 {
		return "", false
	}
	var payload struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", false
	}
	const prefix = "refs/heads/"
	if !strings.HasPrefix(payload.Ref, prefix) {
		// refs/tags/*, or an unexpected shape. Not a branch.
		return "", false
	}
	name := strings.TrimPrefix(payload.Ref, prefix)
	if name == "" {
		return "", false
	}
	return name, true
}
