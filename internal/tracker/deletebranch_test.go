package tracker

import (
	"context"
	"errors"
	"net/http"
	"testing"

	forges "github.com/git-pkgs/forge"
	gogithub "github.com/google/go-github/v82/github"
)

// fakeBranchService is a forges.BranchService that returns a preset error from
// Delete so DeleteBranch's idempotency folding can be exercised end-to-end.
type fakeBranchService struct {
	deleteErr error
}

func (s *fakeBranchService) List(context.Context, string, string, forges.ListBranchOpts) ([]forges.Branch, error) {
	panic("not implemented")
}
func (s *fakeBranchService) Create(context.Context, string, string, string, string) (*forges.Branch, error) {
	panic("not implemented")
}
func (s *fakeBranchService) Delete(context.Context, string, string, string) error {
	return s.deleteErr
}

// TestDeleteBranchFoldsAlreadyGone checks that DeleteBranch normalises the
// "already gone" cases into forges.ErrNotFound so callers that tolerate it
// treat the delete as idempotent (#1236): a GitHub 422 "Reference does not
// exist" and a bare forges.ErrNotFound both surface as ErrNotFound, a
// successful delete surfaces as nil, and an unrelated error passes through.
func TestDeleteBranchFoldsAlreadyGone(t *testing.T) {
	cases := []struct {
		name       string
		deleteErr  error
		wantIsGone bool
		wantErr    bool
	}{
		{"success", nil, false, false},
		{"already not found", forges.ErrNotFound, true, true},
		{
			"github 422 reference does not exist",
			&gogithub.ErrorResponse{
				Response: &http.Response{StatusCode: http.StatusUnprocessableEntity},
				Message:  "Reference does not exist",
			},
			true, true,
		},
		{
			"github 422 unrelated stays an error",
			&gogithub.ErrorResponse{
				Response: &http.Response{StatusCode: http.StatusUnprocessableEntity},
				Message:  "Validation Failed",
			},
			false, true,
		},
		{"unrelated error", errors.New("network unreachable"), false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cli := &Client{
				owner: "o", repo: "r",
				forge: &recordingForge{branches: &fakeBranchService{deleteErr: c.deleteErr}},
			}
			err := cli.DeleteBranch(context.Background(), "issue-1236-x")
			if c.wantErr != (err != nil) {
				t.Fatalf("DeleteBranch err = %v, wantErr = %v", err, c.wantErr)
			}
			if got := errors.Is(err, forges.ErrNotFound); got != c.wantIsGone {
				t.Errorf("errors.Is(err, ErrNotFound) = %v, want %v (err = %v)", got, c.wantIsGone, err)
			}
		})
	}
}
