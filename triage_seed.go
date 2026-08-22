package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// newTriageCmd groups the triage helpers. Today it has one child, `seed`,
// which applies the built-in triage prompt's input label to a repo's
// untriaged backlog so agentloop's triage loop picks the issues up. The
// per-issue triage decision (close / queue / backlog / needs-a-human) is made
// by the agent — this command only feeds the loop.
func newTriageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "triage",
		Short:         "Triage helpers (seed the triage loop's input label)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newTriageSeedCmd())
	return cmd
}

// newTriageSeedCmd implements:
//
//	agentloop triage seed --repo guettli/otelhouse [--limit N] [--dry-run]
//
// It lists every OPEN issue that carries no loop/* label — i.e. one the state
// machine has never touched — and adds the triage prompt's input label
// (loop/triage) so the triage loop will pick it up on its next tick. Issues
// already carrying any loop/* label are left alone: they are either mid-flight
// or already have a decision, and re-seeding them would corrupt the
// single-loop-label-per-issue invariant.
//
// The forge token comes from the environment the same way every other command
// resolves it (GITHUB_TOKEN / GH_TOKEN / FORGE_TOKEN, via tracker.New). With
// --dry-run nothing is written: it prints the issues it would seed and exits,
// which is the safe way to preview a large backlog before touching it.
func newTriageSeedCmd() *cobra.Command {
	var (
		repo   string
		limit  int
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:           "seed",
		Short:         "Add the triage label to a repo's untriaged open issues",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(repo) == "" {
				return fmt.Errorf("--repo is required (e.g. guettli/otelhouse or a full repo URL)")
			}
			return runTriageSeed(cmd.Context(), cmd.OutOrStdout(), repo, limit, dryRun)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "target repository as owner/name or a full URL")
	cmd.Flags().IntVar(&limit, "limit", 0, "seed at most this many issues (0 = no limit)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list the issues that would be seeded without writing anything")
	return cmd
}

// triageInputLabel returns the input label of the built-in triage prompt, so
// the seed command and the running loop always agree on which label triggers
// triage even if the built-in is renamed.
func triageInputLabel() (string, error) {
	p, err := config.LoadDefaultPrompt("triage")
	if err != nil {
		return "", err
	}
	return p.InputLabel, nil
}

// triageParkingLabels returns the built-in triage prompt's parking labels: the
// route targets that take an issue out of the loop WITHOUT leaving a loop/*
// label behind (e.g. `later`, applied on a `backlog` decision). It is derived
// from every plain, non-sentinel route target rather than one hardcoded label,
// so it stays correct if a route is renamed or another parking route is added.
// These labels mark an issue as already-decided, so the seed command must not
// re-triage them — otherwise `seed` would churn parked issues on every run.
func triageParkingLabels() (map[string]bool, error) {
	p, err := config.LoadDefaultPrompt("triage")
	if err != nil {
		return nil, err
	}
	parked := map[string]bool{}
	for _, target := range p.Routes {
		if target == config.SupervisorLabel || target == config.RouteClose {
			continue
		}
		if strings.HasPrefix(target, config.LabelNamespace) {
			continue
		}
		parked[target] = true
	}
	return parked, nil
}

// repoURLFromFlag turns a --repo value into a URL forges.ParseRepoURL accepts.
// A bare "owner/name" is assumed to be on github.com (every repo this command
// targets today); anything containing "://" or a host is passed through.
func repoURLFromFlag(repo string) string {
	repo = strings.TrimSpace(repo)
	if strings.Contains(repo, "://") || strings.HasPrefix(repo, "git@") {
		return repo
	}
	if parts := strings.Split(repo, "/"); len(parts) == 2 {
		return "https://github.com/" + repo
	}
	return repo
}

// isUntriaged reports whether the issue is safe to seed: it carries no loop/*
// label (the state machine has never handled it) AND none of the triage
// prompt's parking labels (a `backlog` decision parks an issue on a plain label
// like `later` with no loop/* label, and re-seeding it would churn an issue the
// triage agent has already decided on).
func isUntriaged(iss forges.Issue, parked map[string]bool) bool {
	for _, l := range iss.Labels {
		if strings.HasPrefix(l.Name, config.LabelNamespace) {
			return false
		}
		if parked[l.Name] {
			return false
		}
	}
	return true
}

// runTriageSeed is the seed command body, factored out so it is testable
// without cobra plumbing.
func runTriageSeed(ctx context.Context, out io.Writer, repo string, limit int, dryRun bool) error {
	input, err := triageInputLabel()
	if err != nil {
		return err
	}
	parked, err := triageParkingLabels()
	if err != nil {
		return err
	}
	repoURL := repoURLFromFlag(repo)
	tr, err := tracker.New(ctx, repoURL)
	if err != nil {
		return err
	}

	issues, err := tr.ListIssues(ctx, true /* openOnly */)
	if err != nil {
		return fmt.Errorf("list open issues: %w", err)
	}

	// Ensure the label exists before we try to attach it — a repo whose triage
	// loop has never run will not have loop/triage yet, and SetLabels against a
	// non-existent label fails on some forges. Skipped in dry-run: a preview
	// must not mutate the repo.
	if !dryRun {
		if err := tr.EnsureLabel(ctx, input, "Selected for triage: agentloop's triage agent will decide what happens to this issue."); err != nil {
			return fmt.Errorf("ensure %s label: %w", input, err)
		}
	}

	seeded := 0
	for _, iss := range issues {
		if !isUntriaged(iss, parked) {
			continue
		}
		if limit > 0 && seeded >= limit {
			break
		}
		if dryRun {
			_, _ = fmt.Fprintf(out, "would seed #%d %s\n", iss.Number, iss.Title)
			seeded++
			continue
		}
		names := make([]string, 0, len(iss.Labels)+1)
		for _, l := range iss.Labels {
			names = append(names, l.Name)
		}
		names = append(names, input)
		if err := tr.SetLabels(ctx, iss.Number, names); err != nil {
			return fmt.Errorf("seed #%d: %w", iss.Number, err)
		}
		_, _ = fmt.Fprintf(out, "seeded #%d %s\n", iss.Number, iss.Title)
		seeded++
	}

	verb := "seeded"
	if dryRun {
		verb = "would seed"
	}
	_, _ = fmt.Fprintf(out, "%s %d issue(s) with %q\n", verb, seeded, input)
	return nil
}
