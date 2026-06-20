package loop

import (
	"context"
	"errors"
	"fmt"
)

// errMirrorLag is returned by ensureCloneCache / ensureCloneAtSHA when the
// forge advertises a HEAD SHA that the local clone (after fetch from
// `repoURL`) does not contain. The tick logs it once and skips dispatch so
// the agent does not work on a stale checkout (issue #449). A later tick (or
// webhook redelivery) retries — by then the mirror is expected to have caught
// up, or the operator has noticed and fixed the misconfiguration.
type errMirrorLag struct {
	RepoURL  string
	Branch   string
	Expected string
	CloneDir string
}

func (e *errMirrorLag) Error() string {
	return fmt.Sprintf(
		"mirror lag: %s branch %q HEAD %s is not present in clone %s; the configured repoURL is behind the issue tracker (see issue #449)",
		e.RepoURL, e.Branch, e.Expected, e.CloneDir)
}

// isMirrorLag reports whether err is (or wraps) an errMirrorLag.
func isMirrorLag(err error) bool {
	var e *errMirrorLag
	return errors.As(err, &e)
}

// verifyCloneAtSHA returns errMirrorLag when sha is non-empty and absent from
// dir. An empty sha disables the check (the forge did not report one — e.g.
// the test fake or a tracker that has not implemented BranchHeadSHA). A
// HasCommit error other than "absent" is returned as-is so a corrupt clone
// surfaces an explicit failure rather than masquerading as mirror lag.
func (r *Runner) verifyCloneAtSHA(ctx context.Context, repoURL, branch, dir, sha string) error {
	if sha == "" {
		return nil
	}
	ok, err := r.hasCommit(ctx, dir, sha)
	if err != nil {
		return err
	}
	if !ok {
		return &errMirrorLag{RepoURL: repoURL, Branch: branch, Expected: sha, CloneDir: dir}
	}
	return nil
}
