package configdb

import (
	"context"
	"fmt"
	"log/slog"
	"sort"

	"github.com/guettli/agentloop/internal/config"
)

// ReseedChange records that ReseedBuiltinPrompts touched one prompt row from
// the embedded defaults. When Added is true the prompt did not exist in the
// repo and was inserted whole; otherwise Fields names the parts that drifted
// on an existing row (a subset of "body", "routes", "questionsLabel",
// "parkingLabels") so the caller can log exactly what a rollout changed.
type ReseedChange struct {
	Repo   string
	Prompt string
	Fields []string
	Added  bool
}

// ReseedBuiltinPrompts brings every repo's built-in prompts into line with the
// embedded defaults (config.DefaultNames). It does two things:
//
//  1. Refreshes every existing builtin=1 prompt whose body / routes /
//     questionsLabel / parkingLabels has drifted, so an updated binary carries
//     its new prompt text into every existing repo instead of leaving stale
//     bodies in config.db forever (issue #1029).
//  2. Inserts any built-in default a repo is missing entirely, so a newly
//     shipped built-in (e.g. the triage prompt) reaches existing repos on the
//     next rollout instead of only brand-new repos seeded through the Web UI.
//     A repo that intentionally deleted a built-in will see it come back — that
//     is the accepted trade-off: adding a missing default is far more common
//     than deliberately removing one, and the alternative (new built-ins never
//     reaching existing repos) is the worse failure mode.
//
// Both operations are lossless for user edits: builtin=1 means no user has ever
// edited the prompt — UpdateRepoPrompt clears the flag on every PUT — so
// refreshing can never clobber a user override, and a user-authored prompt that
// happens to share a default's name (builtin=0) is left untouched by the
// refresh pass and blocks the insert pass (the name is already present).
//
// On the refresh pass only body, prompt_route, questions_label and
// prompt_parking_label are updated; the stored labels and scalar knobs are
// deliberately left as-is so a future
// default-label rename cannot silently move the forge labels a running loop
// watches. Inserted prompts, by contrast, take all of the default's labels and
// knobs — they have no prior forge state to preserve. The whole operation is
// content-comparing, so a store already in sync makes no writes and returns an
// empty slice.
func (s *Store) ReseedBuiltinPrompts(ctx context.Context) ([]ReseedChange, error) {
	repos, err := s.LoadAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("configdb: reseed builtins: %w", err)
	}

	// Cache the embedded defaults once; there are only a handful of them and
	// LoadDefaultPrompt re-parses the embedded markdown on every call.
	bases := make(map[string]*config.Prompt, len(config.DefaultNames))
	for _, name := range config.DefaultNames {
		base, err := config.LoadDefaultPrompt(name)
		if err != nil {
			return nil, fmt.Errorf("configdb: reseed builtins: load default %q: %w", name, err)
		}
		bases[name] = base
	}

	var changes []ReseedChange
	for _, repo := range repos {
		present := make(map[string]bool, len(repo.Prompts))
		for _, p := range repo.Prompts {
			present[p.Name] = true
			base, ok := bases[p.Name]
			if !ok || !repo.Builtin[p.Name] {
				continue
			}
			fields := driftedFields(p, base)
			if len(fields) == 0 {
				continue
			}
			if err := s.reseedPrompt(ctx, repo.Name, base); err != nil {
				return nil, err
			}
			changes = append(changes, ReseedChange{Repo: repo.Name, Prompt: p.Name, Fields: fields})
		}

		// Insert any default the repo is missing entirely. Walk DefaultNames
		// (not the map) so inserts happen in the canonical order and the
		// change list is deterministic.
		for _, name := range config.DefaultNames {
			if present[name] {
				continue
			}
			if !insertKeepsRepoValid(repo, bases[name]) {
				// The built-in's routes name labels this repo does not have
				// — typically because an operator renamed or relabelled the
				// prompt the default hands off to. Inserting it anyway would
				// write a row that makes Repo.Validate fail forever, and
				// LoadAll aborts on the first invalid repo, so one such repo
				// would take config load down for the whole daemon.
				slog.WarnContext(ctx, "skipping built-in prompt insert: it would make the repo invalid",
					"component", "configdb", "repo", repo.Name, "prompt", name)
				continue
			}
			if err := s.addBuiltinPrompt(ctx, repo.Name, bases[name]); err != nil {
				return nil, err
			}
			changes = append(changes, ReseedChange{Repo: repo.Name, Prompt: name, Added: true})
		}
	}
	return changes, nil
}

// insertKeepsRepoValid reports whether adding base to repo's prompt set leaves
// the repo loadable. A built-in that routes to another prompt's labels (the
// review prompt hands off to the code prompt's input/output labels) is only
// valid in a repo that still has those labels, so the insert is checked
// against this repo rather than assumed.
//
// The check is on a shallow copy: repo itself must not gain the prompt when
// the answer is no.
func insertKeepsRepoValid(repo *config.Repo, base *config.Prompt) bool {
	candidate := *repo
	candidate.Prompts = append(append([]*config.Prompt(nil), repo.Prompts...), base)
	return candidate.Validate() == nil
}

// addBuiltinPrompt inserts a whole built-in prompt (row + routes) into repoName
// as builtin=1, in one transaction. Used by ReseedBuiltinPrompts to backfill a
// newly shipped default into repos created before it existed.
func (s *Store) addBuiltinPrompt(ctx context.Context, repoName string, base *config.Prompt) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("configdb: begin add builtin %q/%q: %w", repoName, base.Name, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertPrompt(ctx, tx, repoName, base, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("configdb: commit add builtin %q/%q: %w", repoName, base.Name, err)
	}
	return nil
}

// driftedFields returns the names of the reseeded parts that differ between the
// stored prompt and the embedded default, in a stable order.
func driftedFields(stored, base *config.Prompt) []string {
	var fields []string
	if stored.Body != base.Body {
		fields = append(fields, "body")
	}
	if !routesEqual(stored.Routes, base.Routes) {
		fields = append(fields, "routes")
	}
	if stored.QuestionsLabel != base.QuestionsLabel {
		fields = append(fields, "questionsLabel")
	}
	if !stringsEqual(stored.ParkingLabels, base.ParkingLabels) {
		fields = append(fields, "parkingLabels")
	}
	return fields
}

func routesEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func stringsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// reseedPrompt overwrites the body, questions_label, prompt_route and
// prompt_parking_label rows of a single builtin prompt with the embedded
// default, in one transaction so a crash mid-write leaves the row fully old or
// fully new.
func (s *Store) reseedPrompt(ctx context.Context, repoName string, base *config.Prompt) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("configdb: begin reseed %q/%q: %w", repoName, base.Name, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE prompt SET body = ?, questions_label = ? WHERE repo_name = ? AND name = ?`,
		base.Body, base.QuestionsLabel, repoName, base.Name,
	); err != nil {
		return fmt.Errorf("configdb: reseed body %q/%q: %w", repoName, base.Name, err)
	}

	// Full replace of the route set: DELETE then re-insert restores routes the
	// stored row is missing (e.g. the #1002 no-change route) and drops any that
	// the default no longer carries.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM prompt_route WHERE repo_name = ? AND prompt_name = ?`,
		repoName, base.Name,
	); err != nil {
		return fmt.Errorf("configdb: reseed clear routes %q/%q: %w", repoName, base.Name, err)
	}
	tokens := make([]string, 0, len(base.Routes))
	for t := range base.Routes {
		tokens = append(tokens, t)
	}
	sort.Strings(tokens)
	for _, tok := range tokens {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO prompt_route (repo_name, prompt_name, token, target) VALUES (?,?,?,?)`,
			repoName, base.Name, tok, base.Routes[tok],
		); err != nil {
			return fmt.Errorf("configdb: reseed route %q/%q/%q: %w", repoName, base.Name, tok, err)
		}
	}

	// Full replace of the parking-label set: a store seeded before #1128 has no
	// declared parking labels, so this writes the default's allowlist (e.g. the
	// triage prompt's `later`) back onto the stored row.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM prompt_parking_label WHERE repo_name = ? AND prompt_name = ?`,
		repoName, base.Name,
	); err != nil {
		return fmt.Errorf("configdb: reseed clear parking labels %q/%q: %w", repoName, base.Name, err)
	}
	for i, lbl := range base.ParkingLabels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO prompt_parking_label (repo_name, prompt_name, label, ordinal) VALUES (?,?,?,?)`,
			repoName, base.Name, lbl, i,
		); err != nil {
			return fmt.Errorf("configdb: reseed parking label %q/%q/%q: %w", repoName, base.Name, lbl, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("configdb: commit reseed %q/%q: %w", repoName, base.Name, err)
	}
	return nil
}
