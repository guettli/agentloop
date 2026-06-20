package tracker

import (
	"context"
	"errors"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// TestProbeRepoHostNotFoundReturnsMismatch verifies a forges.ErrNotFound from
// the repo probe is escalated to ErrRepoHostMismatch with a diagnostic that
// names the host and the owner/repo (issue #449).
func TestProbeRepoHostNotFoundReturnsMismatch(t *testing.T) {
	forge := &fakeForge{getErr: forges.ErrNotFound}

	err := probeRepoHost(context.Background(), forge, "mirror.example", "guettli", "sharedinbox")
	if err == nil {
		t.Fatal("expected ErrRepoHostMismatch")
	}
	if !errors.Is(err, ErrRepoHostMismatch) {
		t.Fatalf("err = %v; want errors.Is(...ErrRepoHostMismatch) = true", err)
	}
	for _, want := range []string{"mirror.example", "guettli", "sharedinbox"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestProbeRepoHostExistingRepoOK verifies the happy path: a successful Get
// is accepted silently.
func TestProbeRepoHostExistingRepoOK(t *testing.T) {
	forge := &fakeForge{repo: &forges.Repository{Name: "agentloop"}}
	if err := probeRepoHost(context.Background(), forge, "github.com", "guettli", "agentloop"); err != nil {
		t.Fatalf("happy path: %v", err)
	}
}

// TestProbeRepoHostTransientErrorIgnored verifies that a non-NotFound error
// (rate limit / outage / network blip) does NOT block startup. The probe is
// purely a guardrail against misconfiguration; transient forge problems are
// surfaced by the existing tracker calls on the next operation.
func TestProbeRepoHostTransientErrorIgnored(t *testing.T) {
	forge := &fakeForge{getErr: errors.New("503 service unavailable")}
	if err := probeRepoHost(context.Background(), forge, "github.com", "guettli", "agentloop"); err != nil {
		t.Fatalf("transient error must be swallowed: %v", err)
	}
}

// fakeForge is a minimal forges.Forge implementation that records a canned
// response for Repos().Get and panics for every other method. Tests reach
// only Repos() so the other panic-stubs guard against accidental new calls.
type fakeForge struct {
	repo   *forges.Repository
	getErr error
}

func (f *fakeForge) Repos() forges.RepoService {
	return &fakeRepoService{repo: f.repo, err: f.getErr}
}

func (f *fakeForge) Issues() forges.IssueService               { panic("not implemented") }
func (f *fakeForge) PullRequests() forges.PullRequestService   { panic("not implemented") }
func (f *fakeForge) Labels() forges.LabelService               { panic("not implemented") }
func (f *fakeForge) Milestones() forges.MilestoneService       { panic("not implemented") }
func (f *fakeForge) Releases() forges.ReleaseService           { panic("not implemented") }
func (f *fakeForge) CI() forges.CIService                      { panic("not implemented") }
func (f *fakeForge) Branches() forges.BranchService            { panic("not implemented") }
func (f *fakeForge) DeployKeys() forges.DeployKeyService       { panic("not implemented") }
func (f *fakeForge) Secrets() forges.SecretService             { panic("not implemented") }
func (f *fakeForge) Notifications() forges.NotificationService { panic("not implemented") }
func (f *fakeForge) Reviews() forges.ReviewService             { panic("not implemented") }
func (f *fakeForge) Files() forges.FileService                 { panic("not implemented") }
func (f *fakeForge) Collaborators() forges.CollaboratorService { panic("not implemented") }
func (f *fakeForge) CommitStatuses() forges.CommitStatusService {
	panic("not implemented")
}
func (f *fakeForge) GetRateLimit(context.Context) (*forges.RateLimit, error) {
	panic("not implemented")
}

type fakeRepoService struct {
	repo *forges.Repository
	err  error
}

func (f *fakeRepoService) Get(context.Context, string, string) (*forges.Repository, error) {
	return f.repo, f.err
}
func (f *fakeRepoService) List(context.Context, string, forges.ListRepoOpts) ([]forges.Repository, error) {
	panic("not implemented")
}
func (f *fakeRepoService) Create(context.Context, forges.CreateRepoOpts) (*forges.Repository, error) {
	panic("not implemented")
}
func (f *fakeRepoService) Edit(context.Context, string, string, forges.EditRepoOpts) (*forges.Repository, error) {
	panic("not implemented")
}
func (f *fakeRepoService) Delete(context.Context, string, string) error { panic("not implemented") }
func (f *fakeRepoService) Fork(context.Context, string, string, forges.ForkRepoOpts) (*forges.Repository, error) {
	panic("not implemented")
}
func (f *fakeRepoService) ListForks(context.Context, string, string, forges.ListForksOpts) ([]forges.Repository, error) {
	panic("not implemented")
}
func (f *fakeRepoService) ListTags(context.Context, string, string) ([]forges.Tag, error) {
	panic("not implemented")
}
func (f *fakeRepoService) ListContributors(context.Context, string, string) ([]forges.Contributor, error) {
	panic("not implemented")
}
func (f *fakeRepoService) Search(context.Context, forges.SearchRepoOpts) ([]forges.Repository, error) {
	panic("not implemented")
}
func (f *fakeRepoService) SettingsURL(string) string { panic("not implemented") }
func (f *fakeRepoService) WikiURL(string) string     { panic("not implemented") }
func (f *fakeRepoService) ActionsURL(string) string  { panic("not implemented") }
func (f *fakeRepoService) ReleasesURL(string) string { panic("not implemented") }
func (f *fakeRepoService) BlobURL(string, string, string) string {
	panic("not implemented")
}
