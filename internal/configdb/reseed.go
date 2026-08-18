package configdb

import (
	"context"
	"fmt"
	"sort"

	"github.com/guettli/agentloop/internal/config"
)

// ReseedChange records that ReseedBuiltinPrompts refreshed one prompt row from
// the embedded defaults. Fields names the parts that actually drifted (a
// subset of "body", "routes", "questionsLabel") so the caller can log exactly
// what a rollout changed.
type ReseedChange struct {
	Repo   string
	Prompt string
	Fields []string
}

// ReseedBuiltinPrompts refreshes every builtin=1 prompt whose name is a known
// default (config.DefaultNames) from the embedded defaults, so an updated
// binary carries its new prompt text into every existing repo instead of
// leaving stale bodies in config.db forever (issue #1029).
//
// This is lossless by construction: builtin=1 means no user has ever edited
// the prompt — UpdateRepoPrompt clears the flag on every PUT — so refreshing
// the body/routes/questionsLabel can never clobber a user override. Rows with
// builtin=0 are left untouched.
//
// Only body, prompt_route and questions_label are refreshed; the stored labels
// and scalar knobs are deliberately left as-is so a future default-label rename
// cannot silently move the forge labels a running loop watches. The refresh is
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
		for _, p := range repo.Prompts {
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
	}
	return changes, nil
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

// reseedPrompt overwrites the body, questions_label and prompt_route rows of a
// single builtin prompt with the embedded default, in one transaction so a
// crash mid-write leaves the row fully old or fully new.
func (s *Store) reseedPrompt(ctx context.Context, repoName string, base *config.Prompt) error {
	tx, err := s.db.BeginTx(ctx, nil)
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

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("configdb: commit reseed %q/%q: %w", repoName, base.Name, err)
	}
	return nil
}
