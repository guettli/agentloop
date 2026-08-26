package loop

import (
	"fmt"
	"strings"

	"github.com/guettli/agentloop/internal/repotrigger"
)

func containsToken(body, token string) bool {
	return token != "" && strings.Contains(body, token)
}

// jobRequestBody renders the durable RPC record for a dispatched repo-triggered
// job: a managed YAML envelope carrying the creator-supplied dedup key plus the
// trigger context. The dedupKey is what repoTriggerIssueExists matches on.
func jobRequestBody(sc repotrigger.Scanned, jobName, dedupKey, approvalHash, headSHA string, matched []repotrigger.Blob) string {
	var b strings.Builder
	fmt.Fprintf(&b, "```yaml\n")
	fmt.Fprintf(&b, "name: %s\n", sc.Job.Name)
	fmt.Fprintf(&b, "dedupKey: %s\n", dedupKey)
	fmt.Fprintf(&b, "approvalHash: %s\n", approvalHash)
	fmt.Fprintf(&b, "headSHA: %s\n", headSHA)
	fmt.Fprintf(&b, "kubernetesJob: %s\n", jobName)
	fmt.Fprintf(&b, "config: %s\n", sc.Path)
	if len(matched) == 0 {
		fmt.Fprintf(&b, "matchedPaths: []\n")
	} else {
		fmt.Fprintf(&b, "matchedPaths:\n")
		for _, m := range matched {
			fmt.Fprintf(&b, "  - %s\n", m.Path)
		}
	}
	fmt.Fprintf(&b, "```\n")
	header := "A repo-triggered job was dispatched from a pinned, policy-clamped config. " +
		"This issue is its durable record; it is deduplicated on `dedupKey`.\n\n"
	return appendManagedSection(header+"", jobRequestMarker, b.String())
}

// jobApprovalBody renders a request for the operator to pin a repo-committed
// job config by its content hash before it can run.
func jobApprovalBody(sc repotrigger.Scanned, approvalHash, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Config `%s` cannot run: %s.\n\n", sc.Path, reason)
	fmt.Fprintf(&b, "Pin it operator-side to allow this exact version (loop config `ApprovedJobHashes`):\n\n")
	fmt.Fprintf(&b, "```yaml\n%s: %s\n```\n\n", sc.Job.Name, approvalHash)
	fmt.Fprintf(&b, "Committed config:\n\n```yaml\n%s```\n", ensureTrailingNewline(string(sc.Raw)))
	return appendManagedSection("", jobApprovalMarker, b.String())
}
