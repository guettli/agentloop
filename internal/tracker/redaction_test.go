package tracker

import (
	"context"
	"os"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestClientWritesRunRedaction confirms each Client write that carries a free-text
// body runs redact.Content on it before the body reaches the underlying forge.
// The wiring is the load-bearing piece of issue #581: a future caller that
// forgets to redact must still be safe because the tracker boundary scrubs
// every outbound body. Each subtest sets an env-var secret and a well-known
// token pattern in the body, then asserts neither survives to the forge.
func TestClientWritesRunRedaction(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "envtokvaluelong12345678901234567")
	dirtyBody := "tok=envtokvaluelong12345678901234567 pat=ghp_" + strings.Repeat("A", 36) +
		" url=https://u:p@host.example/r"
	wantBody := "tok=*** pat=*** url=https://***@host.example/r"

	cases := []struct {
		name string
		// run performs the write under test, returning the body the fake
		// forge captured so the test can assert it was redacted.
		run func(t *testing.T, c *Client, fake *recordingForge) string
	}{
		{
			name: "create_comment",
			run: func(t *testing.T, c *Client, fake *recordingForge) string {
				if err := c.CreateComment(context.Background(), 7, dirtyBody); err != nil {
					t.Fatalf("CreateComment: %v", err)
				}
				return fake.issues.lastCommentBody
			},
		},
		{
			name: "update_issue_body",
			run: func(t *testing.T, c *Client, fake *recordingForge) string {
				if err := c.UpdateIssueBody(context.Background(), 7, dirtyBody); err != nil {
					t.Fatalf("UpdateIssueBody: %v", err)
				}
				return fake.issues.lastUpdateBody
			},
		},
		{
			name: "create_issue",
			run: func(t *testing.T, c *Client, fake *recordingForge) string {
				if _, err := c.CreateIssue(context.Background(), "title", dirtyBody, nil); err != nil {
					t.Fatalf("CreateIssue: %v", err)
				}
				return fake.issues.lastCreateBody
			},
		},
		{
			name: "create_pr",
			run: func(t *testing.T, c *Client, fake *recordingForge) string {
				if _, _, err := c.CreatePR(context.Background(), CreatePROpts{
					Head:  "h",
					Base:  "b",
					Title: "t",
					Body:  dirtyBody,
				}); err != nil {
					t.Fatalf("CreatePR: %v", err)
				}
				return fake.prs.lastCreateBody
			},
		},
		{
			name: "update_pr_body",
			run: func(t *testing.T, c *Client, fake *recordingForge) string {
				if err := c.UpdatePRBody(context.Background(), 7, dirtyBody); err != nil {
					t.Fatalf("UpdatePRBody: %v", err)
				}
				return fake.prs.lastUpdateBody
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &recordingForge{
				issues: &recordingIssueService{},
				prs:    &recordingPRService{},
			}
			cli := &Client{forge: fake, owner: "o", repo: "r"}
			got := tc.run(t, cli, fake)
			if got != wantBody {
				t.Errorf("forge received body = %q, want %q", got, wantBody)
			}
			if strings.Contains(got, os.Getenv("GITHUB_TOKEN")) {
				t.Errorf("env secret survived to forge body: %q", got)
			}
		})
	}
}

// recordingForge implements forges.Forge with stub services that record the
// body argument of each write so the tracker-redaction test can read it back.
// Methods unused by these tests panic to flag any accidental dependency on
// services the fake does not cover.
type recordingForge struct {
	issues   *recordingIssueService
	prs      *recordingPRService
	branches forges.BranchService
}

func (f *recordingForge) Issues() forges.IssueService             { return f.issues }
func (f *recordingForge) PullRequests() forges.PullRequestService { return f.prs }
func (f *recordingForge) Repos() forges.RepoService               { panic("not implemented") }
func (f *recordingForge) Labels() forges.LabelService             { panic("not implemented") }
func (f *recordingForge) Milestones() forges.MilestoneService     { panic("not implemented") }
func (f *recordingForge) Releases() forges.ReleaseService         { panic("not implemented") }
func (f *recordingForge) CI() forges.CIService                    { panic("not implemented") }
func (f *recordingForge) Branches() forges.BranchService {
	if f.branches != nil {
		return f.branches
	}
	panic("not implemented")
}
func (f *recordingForge) DeployKeys() forges.DeployKeyService     { panic("not implemented") }
func (f *recordingForge) Secrets() forges.SecretService           { panic("not implemented") }
func (f *recordingForge) Notifications() forges.NotificationService {
	panic("not implemented")
}
func (f *recordingForge) Reviews() forges.ReviewService             { panic("not implemented") }
func (f *recordingForge) Files() forges.FileService                 { panic("not implemented") }
func (f *recordingForge) Collaborators() forges.CollaboratorService { panic("not implemented") }
func (f *recordingForge) CommitStatuses() forges.CommitStatusService {
	panic("not implemented")
}
func (f *recordingForge) GetRateLimit(context.Context) (*forges.RateLimit, error) {
	panic("not implemented")
}

type recordingIssueService struct {
	lastCommentBody string
	lastUpdateBody  string
	lastCreateBody  string
}

func (s *recordingIssueService) CreateComment(_ context.Context, _, _ string, _ int, body string) (*forges.Comment, error) {
	s.lastCommentBody = body
	return &forges.Comment{}, nil
}

func (s *recordingIssueService) Update(_ context.Context, _, _ string, _ int, opts forges.UpdateIssueOpts) (*forges.Issue, error) {
	if opts.Body != nil {
		s.lastUpdateBody = *opts.Body
	}
	return &forges.Issue{}, nil
}

func (s *recordingIssueService) Create(_ context.Context, _, _ string, opts forges.CreateIssueOpts) (*forges.Issue, error) {
	s.lastCreateBody = opts.Body
	return &forges.Issue{Number: 1}, nil
}

func (s *recordingIssueService) Get(context.Context, string, string, int) (*forges.Issue, error) {
	panic("not implemented")
}
func (s *recordingIssueService) List(context.Context, string, string, forges.ListIssueOpts) ([]forges.Issue, error) {
	panic("not implemented")
}
func (s *recordingIssueService) Close(context.Context, string, string, int) error {
	panic("not implemented")
}
func (s *recordingIssueService) Reopen(context.Context, string, string, int) error {
	panic("not implemented")
}
func (s *recordingIssueService) Delete(context.Context, string, string, int) error {
	panic("not implemented")
}
func (s *recordingIssueService) ListComments(context.Context, string, string, int) ([]forges.Comment, error) {
	panic("not implemented")
}
func (s *recordingIssueService) ListReactions(context.Context, string, string, int, int64) ([]forges.Reaction, error) {
	panic("not implemented")
}
func (s *recordingIssueService) AddReaction(context.Context, string, string, int, int64, string) (*forges.Reaction, error) {
	panic("not implemented")
}
func (s *recordingIssueService) ListURL(string) string { panic("not implemented") }

type recordingPRService struct {
	lastCreateBody string
	lastUpdateBody string
}

func (s *recordingPRService) Create(_ context.Context, _, _ string, opts forges.CreatePROpts) (*forges.PullRequest, error) {
	s.lastCreateBody = opts.Body
	return &forges.PullRequest{Number: 1}, nil
}

func (s *recordingPRService) Update(_ context.Context, _, _ string, _ int, opts forges.UpdatePROpts) (*forges.PullRequest, error) {
	if opts.Body != nil {
		s.lastUpdateBody = *opts.Body
	}
	return &forges.PullRequest{}, nil
}

func (s *recordingPRService) Get(context.Context, string, string, int) (*forges.PullRequest, error) {
	panic("not implemented")
}
func (s *recordingPRService) List(context.Context, string, string, forges.ListPROpts) ([]forges.PullRequest, error) {
	panic("not implemented")
}
func (s *recordingPRService) Close(context.Context, string, string, int) error {
	panic("not implemented")
}
func (s *recordingPRService) Reopen(context.Context, string, string, int) error {
	panic("not implemented")
}
func (s *recordingPRService) Merge(context.Context, string, string, int, forges.MergePROpts) error {
	panic("not implemented")
}
func (s *recordingPRService) Diff(context.Context, string, string, int) (string, error) {
	panic("not implemented")
}
func (s *recordingPRService) CreateComment(context.Context, string, string, int, string) (*forges.Comment, error) {
	panic("not implemented")
}
func (s *recordingPRService) ListComments(context.Context, string, string, int) ([]forges.Comment, error) {
	panic("not implemented")
}
func (s *recordingPRService) ListReactions(context.Context, string, string, int, int64) ([]forges.Reaction, error) {
	panic("not implemented")
}
func (s *recordingPRService) AddReaction(context.Context, string, string, int, int64, string) (*forges.Reaction, error) {
	panic("not implemented")
}
func (s *recordingPRService) ListURL(string) string { panic("not implemented") }
