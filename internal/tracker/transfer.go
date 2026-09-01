package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	forges "github.com/git-pkgs/forge"
)

// ErrTransferUnsupported is returned by TransferIssue when the bound forge
// cannot move an issue between repositories via its API. GitHub is the only
// backend with a native issue-transfer mutation (transferIssue); GitLab,
// Gitea and Forgejo expose no equivalent, so the repo-routing lane (issue
// #1047) falls back to asking a human to move the issue by hand.
var ErrTransferUnsupported = errors.New("issue transfer is not supported on this forge")

// TransferIssue moves the issue identified by number out of the bound
// repository into targetOwner/targetRepo (which must live on the SAME forge
// host — GitHub only transfers within one host) and returns the transferred
// issue's new URL. It resolves the source issue and target repository GraphQL
// node IDs, then runs the transferIssue mutation. The forge token must have
// write access to both repositories; a permission or scope error surfaces as
// the GraphQL error message so the caller can explain that a manual move is
// needed.
func (c *Client) TransferIssue(ctx context.Context, number int, targetOwner, targetRepo string) (string, error) {
	if c.forgeType != forges.GitHub {
		return "", ErrTransferUnsupported
	}
	issueID, repoID, err := c.transferNodeIDs(ctx, number, targetOwner, targetRepo)
	if err != nil {
		return "", err
	}
	return c.transferIssueMutation(ctx, issueID, repoID)
}

// transferNodeIDs resolves, in one GraphQL query, the node ID of the source
// issue (number in the bound repo) and the node ID of the target repository.
// A nil issue or repository in the response is turned into a descriptive
// error so the caller does not attempt the mutation with an empty ID.
func (c *Client) transferNodeIDs(ctx context.Context, number int, targetOwner, targetRepo string) (issueID, repoID string, err error) {
	const query = `query($owner:String!,$repo:String!,$number:Int!,$towner:String!,$trepo:String!){` +
		`source:repository(owner:$owner,name:$repo){issue(number:$number){id}}` +
		`target:repository(owner:$towner,name:$trepo){id}}`
	data, err := c.graphQLDo(ctx, "resolve transfer ids", map[string]any{
		"query": query,
		"variables": map[string]any{
			"owner":  c.owner,
			"repo":   c.repo,
			"number": number,
			"towner": targetOwner,
			"trepo":  targetRepo,
		},
	})
	if err != nil {
		return "", "", err
	}
	var v struct {
		Source *struct {
			Issue *struct {
				ID string `json:"id"`
			} `json:"issue"`
		} `json:"source"`
		Target *struct {
			ID string `json:"id"`
		} `json:"target"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return "", "", fmt.Errorf("decode transfer ids: %w", err)
	}
	if v.Source == nil || v.Source.Issue == nil || v.Source.Issue.ID == "" {
		return "", "", fmt.Errorf("source issue #%d not found on %s/%s", number, c.owner, c.repo)
	}
	if v.Target == nil || v.Target.ID == "" {
		return "", "", fmt.Errorf("target repository %s/%s not found", targetOwner, targetRepo)
	}
	return v.Source.Issue.ID, v.Target.ID, nil
}

// transferIssueMutation runs the transferIssue mutation and returns the
// transferred issue's new URL. A response with no issue payload is treated as
// a failure so the caller never reports a phantom success.
func (c *Client) transferIssueMutation(ctx context.Context, issueID, repoID string) (string, error) {
	const mutation = `mutation($issueId:ID!,$repositoryId:ID!){` +
		`transferIssue(input:{issueId:$issueId,repositoryId:$repositoryId}){issue{url number}}}`
	data, err := c.graphQLDo(ctx, "transfer issue", map[string]any{
		"query": mutation,
		"variables": map[string]any{
			"issueId":      issueID,
			"repositoryId": repoID,
		},
	})
	if err != nil {
		return "", err
	}
	var v struct {
		TransferIssue *struct {
			Issue *struct {
				URL    string `json:"url"`
				Number int    `json:"number"`
			} `json:"issue"`
		} `json:"transferIssue"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return "", fmt.Errorf("decode transfer issue: %w", err)
	}
	if v.TransferIssue == nil || v.TransferIssue.Issue == nil {
		return "", fmt.Errorf("transfer issue: forge returned no transferred issue")
	}
	return v.TransferIssue.Issue.URL, nil
}

// graphQLEnvelope is the standard GitHub GraphQL response envelope: a raw
// data payload plus a top-level errors array. GraphQL returns HTTP 200 even
// when the query failed, so graphQLDo inspects Errors rather than relying on
// the status code alone.
type graphQLEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors,omitempty"`
}

// graphQLDo POSTs one GraphQL document (payload is the {query, variables} map)
// to the bound host's /graphql endpoint and returns the raw data payload. It
// mirrors graphQLBatchPRStatus's request shaping (headers, rate-limit
// handling) and additionally fails on a non-empty top-level errors array so a
// permission or validation failure is not silently swallowed. op is a short
// label used in error messages.
func (c *Client) graphQLDo(ctx context.Context, op string, payload map[string]any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphQLEndpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", op, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return nil, newHTTPRateLimitError(resp, op)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", op, resp.StatusCode)
	}
	var env graphQLEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("decode %s: %w", op, err)
	}
	if len(env.Errors) > 0 {
		return nil, fmt.Errorf("%s: %s", op, env.Errors[0].Message)
	}
	return env.Data, nil
}
