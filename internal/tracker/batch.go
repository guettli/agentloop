package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"
)

// graphQLBatchSize bounds how many aliased pullRequest selections one
// BatchPRStatus query carries. GitHub rejects GraphQL queries whose node-cost
// estimate exceeds the per-call budget; 50 PRs per query stays comfortably
// inside the limit while still collapsing ~all real-world loop sweeps into
// one or two calls.
const graphQLBatchSize = 50

// BatchPRStatus fetches the auto-merge / CI-gate view for every PR in nums in
// a small constant number of forge calls. On GitHub the implementation uses
// one GraphQL POST per chunk of graphQLBatchSize PRs (aliased
// pullRequest(number:) selections); on other forges it falls back to the
// existing per-PR primitives so behaviour is identical until each backend
// grows its own batching story.
//
// Numbers that the forge does not know about are absent from the returned
// map (no error). A request-level error (network, 5xx, GraphQL transport
// failure) is propagated so callers can fall through to the per-PR path on
// the next tick; per-PR GraphQL errors are tolerated so one broken alias does
// not poison the rest of the batch.
func (c *Client) BatchPRStatus(ctx context.Context, nums []int) (map[int]*PRStatus, error) {
	if len(nums) == 0 {
		return map[int]*PRStatus{}, nil
	}
	if c.forgeType != forges.GitHub {
		return c.batchPRStatusFallback(ctx, nums)
	}
	out := make(map[int]*PRStatus, len(nums))
	for i := 0; i < len(nums); i += graphQLBatchSize {
		end := i + graphQLBatchSize
		if end > len(nums) {
			end = len(nums)
		}
		chunk, err := c.graphQLBatchPRStatus(ctx, nums[i:end])
		if err != nil {
			return nil, err
		}
		for k, v := range chunk {
			out[k] = v
		}
	}
	return out, nil
}

// batchPRStatusFallback is the no-op stub for non-GitHub backends. It
// returns an empty map (no error) so the caller falls through to its
// existing per-PR GetPR + GetCIStatus path on each entry — i.e. behaviour
// on those forges stays exactly as it is today until each one grows its
// own batching primitive. We deliberately do not loop GetPR + GetCIStatus
// here: PRDetail does not carry a head SHA, and resolving one per PR via
// the branchSHA helper would re-introduce the per-issue fan-out the batch
// is meant to eliminate.
func (c *Client) batchPRStatusFallback(_ context.Context, _ []int) (map[int]*PRStatus, error) {
	return map[int]*PRStatus{}, nil
}

// graphQLBatchPRStatus issues one GraphQL POST against GitHub's /graphql
// endpoint with one aliased pullRequest(number:) selection per element of
// nums. The response is decoded into the PRStatus map with mergeable and
// statusCheckRollup translated through the same mapping used by the per-PR
// REST helpers.
func (c *Client) graphQLBatchPRStatus(ctx context.Context, nums []int) (map[int]*PRStatus, error) {
	if len(nums) == 0 {
		return map[int]*PRStatus{}, nil
	}
	body, err := buildBatchPRStatusQuery(c.owner, c.repo, nums)
	if err != nil {
		return nil, err
	}
	u := c.graphQLEndpoint()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build graphql request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, fmt.Errorf("graphql batch pr status: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return nil, newHTTPRateLimitError(resp, "graphql batch pr status")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("graphql batch pr status: HTTP %d", resp.StatusCode)
	}
	var decoded graphQLBatchResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decode graphql batch pr status: %w", err)
	}
	return decoded.toStatusMap(nums), nil
}

// graphQLEndpoint returns the GraphQL endpoint URL for this Client. On
// public github.com the endpoint is api.github.com/graphql; GitHub
// Enterprise hosts use /api/graphql under the bound domain (the REST API
// uses /api/v3, the GraphQL API uses /api/graphql).
func (c *Client) graphQLEndpoint() string {
	if c.apiBase != "" {
		return strings.TrimRight(c.apiBase, "/") + "/graphql"
	}
	if c.domain == "github.com" {
		return "https://api.github.com/graphql"
	}
	return "https://" + c.domain + "/api/graphql"
}

// buildBatchPRStatusQuery composes the GraphQL document and variables that
// fetch the BatchPRStatus payload for nums. Each PR is selected under a
// stable alias (pr<n>) so the response decoder can recover the PR number
// from the alias even though GraphQL aliases are otherwise opaque.
func buildBatchPRStatusQuery(owner, repo string, nums []int) ([]byte, error) {
	if len(nums) == 0 {
		return nil, fmt.Errorf("batchPRStatus: empty PR list")
	}
	var sb strings.Builder
	sb.WriteString("query($owner:String!,$repo:String!){repository(owner:$owner,name:$repo){")
	for _, n := range nums {
		fmt.Fprintf(&sb, "pr%d:pullRequest(number:%d){...F} ", n, n)
	}
	sb.WriteString("}}")
	sb.WriteString(" fragment F on PullRequest {")
	sb.WriteString(" number state merged mergeable mergeStateStatus baseRefName headRefName headRefOid url updatedAt")
	sb.WriteString(" labels(first:50){nodes{name}}")
	sb.WriteString(" commits(last:1){nodes{commit{statusCheckRollup{state}}}}")
	sb.WriteString(" }")
	payload := map[string]any{
		"query": sb.String(),
		"variables": map[string]any{
			"owner": owner,
			"repo":  repo,
		},
	}
	return json.Marshal(payload)
}

// graphQLBatchResponse decodes one GraphQL response carrying aliased
// pullRequest(number:) selections. The repository map keys are the aliases
// (pr<n>); the decoder relies on the alias-to-number mapping the request
// builder applied so a null alias (deleted/non-existent PR) is simply
// absent from the resulting map.
type graphQLBatchResponse struct {
	Data struct {
		Repository map[string]*graphQLPullRequest `json:"repository"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors,omitempty"`
}

// graphQLPullRequest decodes one PR's GraphQL payload. Pointer fields make
// "missing" decodable independent of zero values: mergeable is UNKNOWN when
// null (the GitHub-async case the per-PR REST path also handles).
type graphQLPullRequest struct {
	Number           int    `json:"number"`
	State            string `json:"state"`
	Merged           bool   `json:"merged"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
	BaseRefName      string `json:"baseRefName"`
	HeadRefName      string `json:"headRefName"`
	HeadRefOid       string `json:"headRefOid"`
	URL              string `json:"url"`
	UpdatedAt        string `json:"updatedAt"`
	Labels           struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// toStatusMap walks the GraphQL response and turns each alias entry into a
// PRStatus keyed by the PR number that the request builder embedded in the
// alias. nums is the request-order list so the decoder can recover the
// number from the alias deterministically.
func (r graphQLBatchResponse) toStatusMap(nums []int) map[int]*PRStatus {
	out := make(map[int]*PRStatus, len(nums))
	for _, n := range nums {
		alias := fmt.Sprintf("pr%d", n)
		pr, ok := r.Data.Repository[alias]
		if !ok || pr == nil {
			continue
		}
		out[n] = pr.toStatus(n)
	}
	return out
}

// toStatus converts one GraphQL PullRequest payload into a PRStatus. The
// number is passed in so a malformed response (PR number absent from the
// decoded payload) still keys correctly on the caller-supplied number.
func (p *graphQLPullRequest) toStatus(number int) *PRStatus {
	labels := make([]string, 0, len(p.Labels.Nodes))
	for _, l := range p.Labels.Nodes {
		labels = append(labels, l.Name)
	}
	merged := p.Merged
	state := strings.ToLower(p.State)
	if merged {
		state = "merged"
	}
	mergeability := graphQLMergeable(p.Mergeable)
	ci := graphQLStatusCheckRollupVerdict(p)
	return &PRStatus{
		Number:           number,
		State:            state,
		Mergeability:     mergeability,
		MergeStateStatus: strings.ToUpper(strings.TrimSpace(p.MergeStateStatus)),
		Merged:           merged,
		Head:             p.HeadRefName,
		Base:             p.BaseRefName,
		HeadSHA:          p.HeadRefOid,
		HTMLURL:          p.URL,
		Labels:           labels,
		UpdatedAt:        parseGraphQLTime(p.UpdatedAt),
		CIStatus:         ci,
	}
}

// graphQLMergeable maps GitHub GraphQL's MergeableState enum
// (MERGEABLE/CONFLICTING/UNKNOWN) onto the tracker's tri-state Mergeability.
// An unrecognised value (or the empty string from a malformed payload)
// degrades to MergeableUnknown so callers wait and re-poll rather than act
// on a phantom verdict.
func graphQLMergeable(s string) Mergeability {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "MERGEABLE":
		return MergeableYes
	case "CONFLICTING":
		return MergeableNo
	default:
		return MergeableUnknown
	}
}

// graphQLStatusCheckRollupVerdict folds the rollup state on the PR's head
// commit into a CIStatus. An absent rollup (a repository whose only signals
// are legacy commit statuses, or a PR with no checks posted yet) is
// reported as CIStatusPending so the gate keeps waiting rather than passing
// on no signal — the same precedence as combineCIVerdicts.
func graphQLStatusCheckRollupVerdict(p *graphQLPullRequest) string {
	if p == nil {
		return CIStatusPending
	}
	if len(p.Commits.Nodes) == 0 {
		return CIStatusPending
	}
	roll := p.Commits.Nodes[0].Commit.StatusCheckRollup
	if roll == nil {
		return CIStatusPending
	}
	switch strings.ToUpper(strings.TrimSpace(roll.State)) {
	case "SUCCESS":
		return CIStatusSuccess
	case "FAILURE", "ERROR":
		return CIStatusFailure
	default: // PENDING, EXPECTED, "", …
		return CIStatusPending
	}
}

// parseGraphQLTime parses GitHub's ISO-8601 timestamps. An unparseable
// value collapses to the zero time, matching the REST path's tolerance for
// missing updated_at — the mirror's monotonic guard then refuses to commit
// the row, which is the safe behaviour when the source field is corrupt.
func parseGraphQLTime(s string) time.Time {
	if strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
