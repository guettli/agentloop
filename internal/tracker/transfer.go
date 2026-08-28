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

// TransferTarget names the destination repository for TransferIssue. It carries
// the parsed host/owner/repo (see forges.ParseRepoURL) rather than a raw URL so
// the transfer never has to re-parse and the caller stays the single source of
// truth for what "the matching repo" is.
type TransferTarget struct {
	Domain string
	Owner  string
	Repo   string
}

// ErrTransferUnsupported is returned by TransferIssue when the bound forge has
// no native issue-transfer primitive (everything except GitHub today). The
// caller then falls back to telling the human a manual move is required rather
// than silently dropping the request.
var ErrTransferUnsupported = errors.New("issue transfer is not supported on this forge")

// TransferIssue moves issue number from the bound repository to target using
// GitHub's GraphQL transferIssue mutation, and returns the transferred issue's
// new HTML URL in the target repo. GitHub only allows a transfer between two
// repositories owned by the same account/org that the token can write to; the
// same-owner precondition is the caller's to enforce (it knows the configured
// repo set). On any non-GitHub forge this returns ErrTransferUnsupported.
func (c *Client) TransferIssue(ctx context.Context, number int, target TransferTarget) (string, error) {
	if c.forgeType != forges.GitHub {
		return "", ErrTransferUnsupported
	}
	issueID, repoID, err := c.transferNodeIDs(ctx, number, target)
	if err != nil {
		return "", err
	}
	return c.transferIssueMutation(ctx, issueID, repoID)
}

// transferNodeIDs resolves, in a single GraphQL query, the global node ID of
// the source issue and of the target repository — both required inputs to the
// transferIssue mutation.
func (c *Client) transferNodeIDs(ctx context.Context, number int, target TransferTarget) (issueID, repoID string, err error) {
	query := "query($owner:String!,$repo:String!,$num:Int!,$towner:String!,$trepo:String!){" +
		"source:repository(owner:$owner,name:$repo){issue(number:$num){id}}" +
		"target:repository(owner:$towner,name:$trepo){id}}"
	payload := map[string]any{
		"query": query,
		"variables": map[string]any{
			"owner":  c.owner,
			"repo":   c.repo,
			"num":    number,
			"towner": target.Owner,
			"trepo":  target.Repo,
		},
	}
	var decoded struct {
		Data struct {
			Source *struct {
				Issue *struct {
					ID string `json:"id"`
				} `json:"issue"`
			} `json:"source"`
			Target *struct {
				ID string `json:"id"`
			} `json:"target"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors,omitempty"`
	}
	if err := c.graphQLDo(ctx, "resolve transfer node ids", payload, &decoded); err != nil {
		return "", "", err
	}
	if len(decoded.Errors) > 0 {
		return "", "", fmt.Errorf("transfer issue: resolve node ids: %s", decoded.Errors[0].Message)
	}
	if decoded.Data.Source == nil || decoded.Data.Source.Issue == nil || decoded.Data.Source.Issue.ID == "" {
		return "", "", fmt.Errorf("transfer issue: source issue #%d not found", number)
	}
	if decoded.Data.Target == nil || decoded.Data.Target.ID == "" {
		return "", "", fmt.Errorf("transfer issue: target repository %s/%s not found", target.Owner, target.Repo)
	}
	return decoded.Data.Source.Issue.ID, decoded.Data.Target.ID, nil
}

// transferIssueMutation runs the transferIssue mutation and returns the
// transferred issue's URL in its new home.
func (c *Client) transferIssueMutation(ctx context.Context, issueID, repoID string) (string, error) {
	payload := map[string]any{
		"query": "mutation($issueId:ID!,$repoId:ID!){transferIssue(input:{issueId:$issueId,repositoryId:$repoId}){issue{number url}}}",
		"variables": map[string]any{
			"issueId": issueID,
			"repoId":  repoID,
		},
	}
	var decoded struct {
		Data struct {
			TransferIssue *struct {
				Issue *struct {
					Number int    `json:"number"`
					URL    string `json:"url"`
				} `json:"issue"`
			} `json:"transferIssue"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors,omitempty"`
	}
	if err := c.graphQLDo(ctx, "transfer issue mutation", payload, &decoded); err != nil {
		return "", err
	}
	if len(decoded.Errors) > 0 {
		return "", fmt.Errorf("transfer issue: %s", decoded.Errors[0].Message)
	}
	if decoded.Data.TransferIssue == nil || decoded.Data.TransferIssue.Issue == nil {
		return "", fmt.Errorf("transfer issue: mutation returned no issue")
	}
	return decoded.Data.TransferIssue.Issue.URL, nil
}

// graphQLDo POSTs a GraphQL payload to the bound host's endpoint and decodes
// the response into out. It mirrors graphQLBatchPRStatus's request shaping and
// rate-limit handling so the two GraphQL callers stay consistent.
func (c *Client) graphQLDo(ctx context.Context, resource string, payload map[string]any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%s: marshal graphql request: %w", resource, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.graphQLEndpoint(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: build graphql request: %w", resource, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", resource, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return newHTTPRateLimitError(resp, resource)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", resource, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s: decode graphql response: %w", resource, err)
	}
	return nil
}
