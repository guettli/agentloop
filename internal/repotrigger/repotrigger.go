// Package repotrigger implements repo-committed, operator-pinned Kubernetes
// Jobs triggered by git changes (issue #1209).
//
// A watched repo commits job configs under .agentloop/jobs/*.yaml. Each config
// declares WHEN it runs (matched paths/branches) and WHAT it runs (a Pod spec).
// The security model has three independent gates, none of which this package's
// caller may skip:
//
//   - Opt-in: the feature is off unless the operator enables it on the loop.
//   - Pin-by-hash: a config runs only at a content hash the operator approved,
//     so a contributor (or an agent) committing a new/edited config cannot run
//     it until a human pins that exact version. See ApprovalHash / Decide.
//   - Policy clamp: even a pinned config is dispatched under a fixed namespace,
//     a restricted ServiceAccount, automountServiceAccountToken=false, and a
//     hard deny on secret/volume/SA-override fields. See Clamp.
//
// Everything here is pure (the only I/O is reading the checkout in Scan) so the
// gates are unit-testable without a cluster or a forge.
package repotrigger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"gopkg.in/yaml.v3"
)

// JobsDir is the repo-relative directory scanned for job configs.
const JobsDir = ".agentloop/jobs"

// RepoTriggeredJob is a single job config committed in the watched repo.
type RepoTriggeredJob struct {
	// Name is a DNS-1123 label; it becomes part of the dispatched Job's name
	// and labels, and is the key the operator pins in ApprovedJobHashes.
	Name string `yaml:"name"`
	// On declares which changes trigger the job.
	On On `yaml:"on"`
	// Retry, when set (Go duration, e.g. "30m"), is a coarse re-dispatch
	// interval on failure. Empty or "0" means run once, never retry.
	Retry string `yaml:"retry,omitempty"`
	// Job is the Pod spec (the dispatched Job's spec.template.spec): containers
	// and the like. agentloop supplies the Job/metadata/namespace wrapper and
	// clamps this spec (see Clamp); operator-owned fields set here are ignored
	// or rejected.
	Job map[string]any `yaml:"job"`
}

// On declares the trigger conditions for a RepoTriggeredJob.
type On struct {
	// Paths is a non-empty list of globs (doublestar **). A change to any file
	// matching any glob triggers the job.
	Paths []string `yaml:"paths"`
	// Branches, when non-empty, restricts triggering to changes on a matched
	// branch. Empty means "the loop's head branch only" (the caller supplies
	// the head branch it watches).
	Branches []string `yaml:"branches,omitempty"`
}

// Scanned is a parsed job config plus the exact committed bytes it was parsed
// from — the approval hash is computed over Raw so the operator pins precisely
// what is on disk.
type Scanned struct {
	Job  RepoTriggeredJob
	Raw  []byte
	Path string // repo-relative path of the config file
}

// RetryDuration parses Retry. Empty or "0" yields (0, nil): run once.
func (j RepoTriggeredJob) RetryDuration() (time.Duration, error) {
	if j.Retry == "" || j.Retry == "0" {
		return 0, nil
	}
	return time.ParseDuration(j.Retry)
}

var dns1123Re = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Validate checks the config is well-formed. It does NOT judge safety — that is
// Clamp's job at dispatch time.
func (j RepoTriggeredJob) Validate() error {
	if !dns1123Re.MatchString(j.Name) || len(j.Name) > 63 {
		return fmt.Errorf("name %q is not a DNS-1123 label", j.Name)
	}
	if len(j.On.Paths) == 0 {
		return errors.New("on.paths must list at least one glob")
	}
	for _, p := range j.On.Paths {
		if p == "" {
			return errors.New("on.paths contains an empty glob")
		}
	}
	if _, err := j.RetryDuration(); err != nil {
		return fmt.Errorf("retry %q: %w", j.Retry, err)
	}
	if len(j.Job) == 0 {
		return errors.New("job (pod spec) must not be empty")
	}
	if _, ok := j.Job["containers"]; !ok {
		return errors.New("job.containers is required")
	}
	return nil
}

// Scan reads every .agentloop/jobs/*.yaml under root and returns the valid
// configs. Invalid files are skipped and reported in the (joined) error so one
// bad file never blocks the rest.
func Scan(root string) ([]Scanned, error) {
	dir := filepath.Join(root, JobsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("repotrigger: read %s: %w", dir, err)
	}
	var (
		out  []Scanned
		errs []error
	)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := filepath.Ext(e.Name())
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names) // deterministic order
	for _, name := range names {
		rel := filepath.Join(JobsDir, name)
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rel, err))
			continue
		}
		var job RepoTriggeredJob
		if err := yaml.Unmarshal(raw, &job); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rel, err))
			continue
		}
		if err := job.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rel, err))
			continue
		}
		out = append(out, Scanned{Job: job, Raw: raw, Path: rel})
	}
	return out, errors.Join(errs...)
}
