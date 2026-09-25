package configdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// ErrNotFound is returned by LoadOne when no repo row exists for the given
// name. Callers can distinguish "no such repo" from a genuine DB error with
// errors.Is.
var ErrNotFound = errors.New("configdb: repo not found")

// ErrAlreadyExists is returned by CreateRepo when a row with the same name is
// already present. Distinct from UpsertRepo, which quietly replaces — the
// "new repo" endpoint uses CreateRepo so a mistyped name cannot silently
// clobber a live loop.
var ErrAlreadyExists = errors.New("configdb: repo already exists")

// UpsertRepo writes r and its Prompts into the store, replacing any existing
// rows for the same repo name. Everything runs in a single transaction so a
// mid-write crash leaves the repo either fully at the previous version or
// fully at the new one — never half-migrated.
//
// r is validated first with r.Validate(). Storing an already-invalid Repo is
// a programmer error and yields an error before the write is attempted.
func (s *Store) UpsertRepo(ctx context.Context, r *config.Repo) error {
	if r == nil {
		return fmt.Errorf("configdb: UpsertRepo: repo is nil")
	}
	if r.Config == nil {
		return fmt.Errorf("configdb: UpsertRepo: repo %q has nil Config", r.Name)
	}
	// Repo.Validate only enforces cross-prompt structural invariants; the
	// Config's own rules (usernames non-empty, webhookSecret length, etc.)
	// live on Config.Validate — call both so a malformed Config cannot be
	// persisted the way it cannot be loaded from a config.yaml.
	if err := r.Config.Validate(); err != nil {
		return fmt.Errorf("configdb: UpsertRepo %q: %w", r.Name, err)
	}
	// Prompt-level rules (label prefixes, non-empty body, budget non-negativity,
	// …) live on Prompt.Validate; Repo.Validate only covers cross-prompt
	// invariants. Call it here so the store honours the same "validate before
	// write" contract — otherwise a subsequent LoadOne would fail on rows the
	// caller believes were persisted successfully.
	for _, p := range r.Prompts {
		if err := p.Validate(); err != nil {
			return fmt.Errorf("configdb: UpsertRepo %q: prompt %q: %w", r.Name, p.Name, err)
		}
	}
	if err := r.Validate(); err != nil {
		return fmt.Errorf("configdb: UpsertRepo %q: %w", r.Name, err)
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("configdb: begin UpsertRepo %q: %w", r.Name, err)
	}
	defer func() { _ = tx.Rollback() }()

	// A full replace (DELETE then INSERT) is simpler and safer than diffing
	// each side table row-by-row. ON DELETE CASCADE fans out to
	// repo_username / repo_exclusion_label / repo_supervisor_notify_url /
	// prompt / prompt_route so a single DELETE clears the entire subtree.
	if _, err := tx.ExecContext(ctx, `DELETE FROM repo WHERE name = ?`, r.Name); err != nil {
		return fmt.Errorf("configdb: clear repo %q: %w", r.Name, err)
	}

	cfg := r.Config
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO repo (
			name, dir,
			repo_url, bot_username, head_branch,
			rate_limit_window_sec, rate_limit_max, default_prompts,
			idle_alert_window_sec, stuck_alert_window_sec,
			webhook_secret, worker_image, devcontainer,
			acpx_config,
			chat_enabled, chat_question_route, chat_retention_sec,
			repo_triggered_jobs, repo_job_service_account,
			repo_routing_enabled, max_issue_cost_usd,
			sre_alerts_enabled
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.Name, r.Dir,
		cfg.RepoURL, cfg.BotUsername, cfg.HeadBranch,
		durationToSec(cfg.RateLimitWindow), cfg.RateLimitMax, boolToInt(cfg.DefaultPrompts),
		durationToSec(cfg.IdleAlertWindow), durationToSec(cfg.StuckAlertWindow),
		cfg.WebhookSecret, cfg.WorkerImage, boolToInt(cfg.Devcontainer),
		r.AcpxConfigYAML,
		boolToInt(cfg.Chat.Enabled), cfg.Chat.QuestionRoute, durationToSec(cfg.Chat.Retention),
		boolToInt(cfg.RepoTriggeredJobs), cfg.RepoJobServiceAccount,
		boolToInt(cfg.RepoRoutingEnabled), cfg.MaxIssueCostUSD,
		boolToInt(cfg.SREAlertsEnabled),
	); err != nil {
		return fmt.Errorf("configdb: insert repo %q: %w", r.Name, err)
	}

	for i, u := range cfg.Usernames {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_username (repo_name, username, is_bot, ordinal) VALUES (?,?,0,?)`,
			r.Name, u, i,
		); err != nil {
			return fmt.Errorf("configdb: insert username[%d] for %q: %w", i, r.Name, err)
		}
	}
	for i, u := range cfg.BotUsernames {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_username (repo_name, username, is_bot, ordinal) VALUES (?,?,1,?)`,
			r.Name, u, i,
		); err != nil {
			return fmt.Errorf("configdb: insert botUsername[%d] for %q: %w", i, r.Name, err)
		}
	}
	for i, lbl := range cfg.ExclusionLabels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_exclusion_label (repo_name, label, ordinal) VALUES (?,?,?)`,
			r.Name, lbl, i,
		); err != nil {
			return fmt.Errorf("configdb: insert exclusionLabel[%d] for %q: %w", i, r.Name, err)
		}
	}
	for i, u := range cfg.SupervisorNotifyURLs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_supervisor_notify_url (repo_name, url, ordinal) VALUES (?,?,?)`,
			r.Name, u, i,
		); err != nil {
			return fmt.Errorf("configdb: insert supervisorNotifyURL[%d] for %q: %w", i, r.Name, err)
		}
	}
	for i, cmd := range cfg.PreflightCommands {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_preflight_command (repo_name, command, ordinal) VALUES (?,?,?)`,
			r.Name, cmd, i,
		); err != nil {
			return fmt.Errorf("configdb: insert preflightCommand[%d] for %q: %w", i, r.Name, err)
		}
	}

	// repo_job_fingerprint: the operator's pin list for repo-triggered jobs
	// (issue #1209). Sorted by job name so a round-trip Upsert -> LoadOne is
	// stable regardless of Go map iteration order.
	{
		names := make([]string, 0, len(cfg.ApprovedJobHashes))
		for name := range cfg.ApprovedJobHashes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO repo_job_fingerprint (repo_name, job_name, content_hash) VALUES (?,?,?)`,
				r.Name, name, cfg.ApprovedJobHashes[name],
			); err != nil {
				return fmt.Errorf("configdb: insert jobFingerprint %q for %q: %w", name, r.Name, err)
			}
		}
	}

	for i, reg := range cfg.RepoJobAllowedRegistries {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_job_allowed_registry (repo_name, registry, ordinal) VALUES (?,?,?)`,
			r.Name, reg, i,
		); err != nil {
			return fmt.Errorf("configdb: insert jobAllowedRegistry[%d] for %q: %w", i, r.Name, err)
		}
	}

	for _, p := range r.Prompts {
		if err := insertPrompt(ctx, tx, r.Name, p, r.Builtin[p.Name]); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("configdb: commit UpsertRepo %q: %w", r.Name, err)
	}
	return nil
}

func insertPrompt(ctx context.Context, tx *sql.Tx, repoName string, p *config.Prompt, builtin bool) error {
	if p == nil {
		return fmt.Errorf("configdb: insert prompt for %q: prompt is nil", repoName)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO prompt (
			repo_name, name, path,
			input_label, in_process_label, output_label,
			open_only, concurrency, timeout_sec,
			max_restarts, max_infra_retries, max_timeouts,
			ci_gate_label, max_ci_fixes, ci_pending_timeout_sec,
			pending_infra_timeout_sec,
			max_issue_updates, max_pr_feedback,
			ci_pass_label, auto_merge_label, waiting_for_review_label,
			merge_method, max_conflict_fixes, merge_fix_concurrency,
			max_unknown_mergeability_polls, update_issue_body,
			builtin, body, questions_label, report_issue,
			tool, reviews_pr, max_review_cycles
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		repoName, p.Name, p.Path,
		p.InputLabel, p.InProcessLabel, p.OutputLabel,
		boolToInt(p.OpenOnly), p.Concurrency, durationToSec(p.Timeout),
		p.MaxRestarts, p.MaxInfraRetries, p.MaxTimeouts,
		p.CIGateLabel, p.MaxCIFixes, durationToSec(p.CIPendingTimeout),
		durationToSec(p.PendingInfraTimeout),
		p.MaxIssueUpdates, p.MaxPRFeedback,
		p.CIPassLabel, p.AutoMergeLabel, p.WaitingForReviewLabel,
		p.MergeMethod, p.MaxConflictFixes, p.MergeFixConcurrency,
		p.MaxUnknownMergeabilityPolls, boolToInt(p.UpdateIssueBody),
		boolToInt(builtin), p.Body, p.QuestionsLabel, boolToInt(p.ReportIssue),
		p.Tool, boolToInt(p.ReviewsPR), p.MaxReviewCycles,
	); err != nil {
		return fmt.Errorf("configdb: insert prompt %q/%q: %w", repoName, p.Name, err)
	}
	// Routes are sorted by token before write so the order is deterministic
	// across the round-trip test, matching how the file loader would surface
	// them (maps in Go have no ordering).
	tokens := make([]string, 0, len(p.Routes))
	for t := range p.Routes {
		tokens = append(tokens, t)
	}
	sort.Strings(tokens)
	for _, tok := range tokens {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO prompt_route (repo_name, prompt_name, token, target) VALUES (?,?,?,?)`,
			repoName, p.Name, tok, p.Routes[tok],
		); err != nil {
			return fmt.Errorf("configdb: insert route %q/%q/%q: %w", repoName, p.Name, tok, err)
		}
	}
	// ParkingLabels are stored in declaration order (ordinal) so the round-trip
	// is stable and Prompt.Validate sees the same allowlist the file loader did.
	for i, lbl := range p.ParkingLabels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO prompt_parking_label (repo_name, prompt_name, label, ordinal) VALUES (?,?,?,?)`,
			repoName, p.Name, lbl, i,
		); err != nil {
			return fmt.Errorf("configdb: insert parking label %q/%q/%q: %w", repoName, p.Name, lbl, err)
		}
	}
	return nil
}

// CreateRepo persists r as a brand-new repo row. It errors with
// ErrAlreadyExists when a row with r.Name is already present so the
// "add a new repo" endpoint cannot silently clobber a live loop; use
// UpsertRepo for the edit surfaces that intentionally replace.
//
// r is validated with the same Config.Validate + Prompt.Validate +
// Repo.Validate contract UpsertRepo enforces, so a malformed row is
// rejected before the transaction opens.
func (s *Store) CreateRepo(ctx context.Context, r *config.Repo) error {
	if r == nil {
		return fmt.Errorf("configdb: CreateRepo: repo is nil")
	}
	if r.Name == "" {
		return fmt.Errorf("configdb: CreateRepo: repo name is required")
	}
	// The existence check runs outside the transaction: UpsertRepo's
	// DELETE-then-INSERT would silently clobber the row we are guarding
	// against, so we do the "row absent?" probe first and let UpsertRepo
	// handle validation + write inside its own transaction. A concurrent
	// second create would still be caught by the row's PRIMARY KEY, but
	// UpsertRepo's DELETE-then-INSERT sequence collapses that race into a
	// silent overwrite. This SELECT resolves the race the store's
	// single-writer connection guarantees is impossible in practice, and
	// keeps the acceptance-test error path (409 on duplicate) reachable.
	var existing string
	err := s.read.QueryRowContext(ctx, `SELECT name FROM repo WHERE name = ?`, r.Name).Scan(&existing)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %q", ErrAlreadyExists, r.Name)
	case errors.Is(err, sql.ErrNoRows):
		// Row absent — fall through and persist.
	default:
		return fmt.Errorf("configdb: probe repo %q: %w", r.Name, err)
	}
	return s.UpsertRepo(ctx, r)
}

// DeleteRepo removes the repo (and, via ON DELETE CASCADE, every side row
// hanging off it) in a single transaction. Deleting a name that does not
// exist is not an error — DeleteRepo is idempotent.
func (s *Store) DeleteRepo(ctx context.Context, name string) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("configdb: begin DeleteRepo %q: %w", name, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM repo WHERE name = ?`, name); err != nil {
		return fmt.Errorf("configdb: delete repo %q: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("configdb: commit DeleteRepo %q: %w", name, err)
	}
	return nil
}

// LoadOne rebuilds the config.Repo for name from the store. Applies the
// same applyDefaults + validate the file loader runs so callers cannot
// observe a malformed repo just because the DB happens to contain one.
func (s *Store) LoadOne(ctx context.Context, name string) (*config.Repo, error) {
	repo, err := s.loadRepoRow(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := s.loadRepoSideTables(ctx, repo); err != nil {
		return nil, err
	}
	if err := s.loadPrompts(ctx, repo); err != nil {
		return nil, err
	}
	repo.Config.ApplyDefaults()
	if err := repo.Config.Validate(); err != nil {
		return nil, fmt.Errorf("configdb: invalid config for repo %q: %w", name, err)
	}
	if err := repo.Validate(); err != nil {
		return nil, fmt.Errorf("configdb: invalid repo %q: %w", name, err)
	}
	return repo, nil
}

// LoadAll returns every repo in the store, sorted by name so callers get a
// stable iteration order.
func (s *Store) LoadAll(ctx context.Context) ([]*config.Repo, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT name FROM repo ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("configdb: list repos: %w", err)
	}
	names, err := scanStrings(rows)
	if err != nil {
		return nil, fmt.Errorf("configdb: scan repo names: %w", err)
	}
	out := make([]*config.Repo, 0, len(names))
	for _, n := range names {
		r, err := s.LoadOne(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) loadRepoRow(ctx context.Context, name string) (*config.Repo, error) {
	var (
		dir, repoURL, botUsername, headBranch   string
		rateLimitWindowSec                      int64
		rateLimitMax                            int
		defaultPrompts                          int
		idleAlertWindowSec, stuckAlertWindowSec int64
		webhookSecret, workerImage              string
		devcontainer                            int
		acpxConfig                              string
		chatEnabled                             int
		chatQuestionRoute                       string
		chatRetentionSec                        int64
		repoTriggeredJobs                       int
		repoJobServiceAccount                   string
		repoRoutingEnabled                      int
		maxIssueCostUSD                         float64
		sreAlertsEnabled                        int
	)
	err := s.read.QueryRowContext(ctx, `
		SELECT dir, repo_url, bot_username, head_branch,
		       rate_limit_window_sec, rate_limit_max, default_prompts,
		       idle_alert_window_sec, stuck_alert_window_sec,
		       webhook_secret, worker_image, devcontainer,
		       acpx_config,
		       chat_enabled, chat_question_route, chat_retention_sec,
		       repo_triggered_jobs, repo_job_service_account,
		       repo_routing_enabled, max_issue_cost_usd,
		       sre_alerts_enabled
		  FROM repo
		 WHERE name = ?`,
		name,
	).Scan(
		&dir, &repoURL, &botUsername, &headBranch,
		&rateLimitWindowSec, &rateLimitMax, &defaultPrompts,
		&idleAlertWindowSec, &stuckAlertWindowSec,
		&webhookSecret, &workerImage, &devcontainer,
		&acpxConfig,
		&chatEnabled, &chatQuestionRoute, &chatRetentionSec,
		&repoTriggeredJobs, &repoJobServiceAccount,
		&repoRoutingEnabled, &maxIssueCostUSD,
		&sreAlertsEnabled,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("configdb: load repo %q: %w", name, err)
	}
	return &config.Repo{
		Name: name,
		Dir:  dir,
		Config: &config.Config{
			RepoURL:          repoURL,
			BotUsername:      botUsername,
			HeadBranch:       headBranch,
			RateLimitWindow:  secToDuration(rateLimitWindowSec),
			RateLimitMax:     rateLimitMax,
			MaxIssueCostUSD:  maxIssueCostUSD,
			DefaultPrompts:   defaultPrompts != 0,
			IdleAlertWindow:  secToDuration(idleAlertWindowSec),
			StuckAlertWindow: secToDuration(stuckAlertWindowSec),
			WebhookSecret:    webhookSecret,
			WorkerImage:      workerImage,
			Devcontainer:     devcontainer != 0,
			Chat: config.ChatConfig{
				Enabled:       chatEnabled != 0,
				QuestionRoute: chatQuestionRoute,
				Retention:     secToDuration(chatRetentionSec),
			},
			RepoTriggeredJobs:     repoTriggeredJobs != 0,
			RepoJobServiceAccount: repoJobServiceAccount,
			RepoRoutingEnabled:    repoRoutingEnabled != 0,
			SREAlertsEnabled:      sreAlertsEnabled != 0,
		},
		Builtin:        map[string]bool{},
		AcpxConfigYAML: acpxConfig,
	}, nil
}

func (s *Store) loadRepoSideTables(ctx context.Context, repo *config.Repo) error {
	// Usernames + BotUsernames come from the same table; is_bot decides
	// which slice each row lands in. ORDER BY (is_bot, ordinal) preserves
	// the write-time ordering per bucket.
	//
	// Each helper fully consumes and closes its *sql.Rows before returning so
	// it never holds a pooled read connection open across a nested query. The
	// read pool has spare connections, so this is no longer a deadlock guard;
	// it just keeps each read from tying up a connection longer than needed.
	if err := s.loadUsernames(ctx, repo); err != nil {
		return err
	}
	if err := s.loadExclusionLabels(ctx, repo); err != nil {
		return err
	}
	if err := s.loadSupervisorURLs(ctx, repo); err != nil {
		return err
	}
	if err := s.loadJobFingerprints(ctx, repo); err != nil {
		return err
	}
	if err := s.loadJobAllowedRegistries(ctx, repo); err != nil {
		return err
	}
	return s.loadPreflightCommands(ctx, repo)
}

func (s *Store) loadUsernames(ctx context.Context, repo *config.Repo) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT username, is_bot FROM repo_username WHERE repo_name = ? ORDER BY is_bot, ordinal`,
		repo.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load usernames for %q: %w", repo.Name, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			u     string
			isBot int
		)
		if err := rows.Scan(&u, &isBot); err != nil {
			return fmt.Errorf("configdb: scan username row for %q: %w", repo.Name, err)
		}
		if isBot != 0 {
			repo.Config.BotUsernames = append(repo.Config.BotUsernames, u)
		} else {
			repo.Config.Usernames = append(repo.Config.Usernames, u)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("configdb: iterate usernames for %q: %w", repo.Name, err)
	}
	return nil
}

func (s *Store) loadExclusionLabels(ctx context.Context, repo *config.Repo) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT label FROM repo_exclusion_label WHERE repo_name = ? ORDER BY ordinal`,
		repo.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load exclusion labels for %q: %w", repo.Name, err)
	}
	strs, err := scanStrings(rows)
	if err != nil {
		return fmt.Errorf("configdb: scan exclusion labels for %q: %w", repo.Name, err)
	}
	repo.Config.ExclusionLabels = strs
	return nil
}

func (s *Store) loadSupervisorURLs(ctx context.Context, repo *config.Repo) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT url FROM repo_supervisor_notify_url WHERE repo_name = ? ORDER BY ordinal`,
		repo.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load supervisor URLs for %q: %w", repo.Name, err)
	}
	strs, err := scanStrings(rows)
	if err != nil {
		return fmt.Errorf("configdb: scan supervisor URLs for %q: %w", repo.Name, err)
	}
	repo.Config.SupervisorNotifyURLs = strs
	return nil
}

func (s *Store) loadPreflightCommands(ctx context.Context, repo *config.Repo) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT command FROM repo_preflight_command WHERE repo_name = ? ORDER BY ordinal`,
		repo.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load preflight commands for %q: %w", repo.Name, err)
	}
	strs, err := scanStrings(rows)
	if err != nil {
		return fmt.Errorf("configdb: scan preflight commands for %q: %w", repo.Name, err)
	}
	repo.Config.PreflightCommands = strs
	return nil
}

// loadJobFingerprints rehydrates Config.ApprovedJobHashes (issue #1209). It
// leaves the map nil when the loop has no pins, so a loop that never used the
// feature round-trips identically (nil in, nil out).
func (s *Store) loadJobFingerprints(ctx context.Context, repo *config.Repo) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT job_name, content_hash FROM repo_job_fingerprint WHERE repo_name = ? ORDER BY job_name`,
		repo.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load job fingerprints for %q: %w", repo.Name, err)
	}
	defer func() { _ = rows.Close() }()
	var m map[string]string
	for rows.Next() {
		var name, hash string
		if err := rows.Scan(&name, &hash); err != nil {
			return fmt.Errorf("configdb: scan job fingerprint for %q: %w", repo.Name, err)
		}
		if m == nil {
			m = map[string]string{}
		}
		m[name] = hash
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("configdb: iterate job fingerprints for %q: %w", repo.Name, err)
	}
	repo.Config.ApprovedJobHashes = m
	return nil
}

func (s *Store) loadJobAllowedRegistries(ctx context.Context, repo *config.Repo) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT registry FROM repo_job_allowed_registry WHERE repo_name = ? ORDER BY ordinal`,
		repo.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load job allowed registries for %q: %w", repo.Name, err)
	}
	strs, err := scanStrings(rows)
	if err != nil {
		return fmt.Errorf("configdb: scan job allowed registries for %q: %w", repo.Name, err)
	}
	repo.Config.RepoJobAllowedRegistries = strs
	return nil
}

func (s *Store) loadPrompts(ctx context.Context, repo *config.Repo) error {
	// Buffer every prompt row before loading routes for any of them so a
	// nested loadRoutes call never runs while the prompt-row iterator still
	// holds a pooled read connection open.
	prompts, err := s.scanPromptRows(ctx, repo)
	if err != nil {
		return err
	}
	for _, p := range prompts {
		if err := s.loadRoutes(ctx, repo.Name, p); err != nil {
			return err
		}
		if err := s.loadParkingLabels(ctx, repo.Name, p); err != nil {
			return err
		}
		if err := p.Validate(); err != nil {
			return fmt.Errorf("configdb: invalid prompt %q/%q: %w", repo.Name, p.Name, err)
		}
		repo.Prompts = append(repo.Prompts, p)
	}
	return nil
}

func (s *Store) scanPromptRows(ctx context.Context, repo *config.Repo) ([]*config.Prompt, error) {
	rows, err := s.read.QueryContext(ctx, `
		SELECT name, path,
		       input_label, in_process_label, output_label,
		       open_only, concurrency, timeout_sec,
		       max_restarts, max_infra_retries, max_timeouts,
		       ci_gate_label, max_ci_fixes, ci_pending_timeout_sec,
		       pending_infra_timeout_sec,
		       max_issue_updates, max_pr_feedback,
		       ci_pass_label, auto_merge_label, waiting_for_review_label,
		       merge_method, max_conflict_fixes, merge_fix_concurrency,
		       max_unknown_mergeability_polls, update_issue_body,
		       builtin, body, questions_label, report_issue,
		       tool, reviews_pr, max_review_cycles
		  FROM prompt
		 WHERE repo_name = ?
		 ORDER BY name`,
		repo.Name,
	)
	if err != nil {
		return nil, fmt.Errorf("configdb: load prompts for %q: %w", repo.Name, err)
	}
	defer func() { _ = rows.Close() }()

	var out []*config.Prompt
	for rows.Next() {
		var (
			p                                               config.Prompt
			openOnly, updateIssueBody, builtin, reportIssue int
			reviewsPR                                       int
			timeoutSec, ciPendingTimeoutSec                 int64
			pendingInfraTimeoutSec                          int64
		)
		if err := rows.Scan(
			&p.Name, &p.Path,
			&p.InputLabel, &p.InProcessLabel, &p.OutputLabel,
			&openOnly, &p.Concurrency, &timeoutSec,
			&p.MaxRestarts, &p.MaxInfraRetries, &p.MaxTimeouts,
			&p.CIGateLabel, &p.MaxCIFixes, &ciPendingTimeoutSec,
			&pendingInfraTimeoutSec,
			&p.MaxIssueUpdates, &p.MaxPRFeedback,
			&p.CIPassLabel, &p.AutoMergeLabel, &p.WaitingForReviewLabel,
			&p.MergeMethod, &p.MaxConflictFixes, &p.MergeFixConcurrency,
			&p.MaxUnknownMergeabilityPolls, &updateIssueBody,
			&builtin, &p.Body, &p.QuestionsLabel, &reportIssue,
			&p.Tool, &reviewsPR, &p.MaxReviewCycles,
		); err != nil {
			return nil, fmt.Errorf("configdb: scan prompt row for %q: %w", repo.Name, err)
		}
		p.OpenOnly = openOnly != 0
		p.UpdateIssueBody = updateIssueBody != 0
		p.ReportIssue = reportIssue != 0
		p.ReviewsPR = reviewsPR != 0
		p.Timeout = secToDuration(timeoutSec)
		p.CIPendingTimeout = secToDuration(ciPendingTimeoutSec)
		p.PendingInfraTimeout = secToDuration(pendingInfraTimeoutSec)
		if builtin != 0 {
			repo.Builtin[p.Name] = true
		}
		pc := p
		out = append(out, &pc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("configdb: iterate prompts for %q: %w", repo.Name, err)
	}
	return out, nil
}

func (s *Store) loadRoutes(ctx context.Context, repoName string, p *config.Prompt) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT token, target FROM prompt_route WHERE repo_name = ? AND prompt_name = ?`,
		repoName, p.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load routes for %q/%q: %w", repoName, p.Name, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tok, target string
		if err := rows.Scan(&tok, &target); err != nil {
			return fmt.Errorf("configdb: scan route for %q/%q: %w", repoName, p.Name, err)
		}
		if p.Routes == nil {
			p.Routes = map[string]string{}
		}
		p.Routes[tok] = target
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("configdb: iterate routes for %q/%q: %w", repoName, p.Name, err)
	}
	return nil
}

func (s *Store) loadParkingLabels(ctx context.Context, repoName string, p *config.Prompt) error {
	rows, err := s.read.QueryContext(ctx,
		`SELECT label FROM prompt_parking_label WHERE repo_name = ? AND prompt_name = ? ORDER BY ordinal`,
		repoName, p.Name,
	)
	if err != nil {
		return fmt.Errorf("configdb: load parking labels for %q/%q: %w", repoName, p.Name, err)
	}
	labels, err := scanStrings(rows)
	if err != nil {
		return fmt.Errorf("configdb: scan parking labels for %q/%q: %w", repoName, p.Name, err)
	}
	p.ParkingLabels = labels
	return nil
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// durationToSec truncates to whole seconds. Every config.Config /
// config.Prompt duration this store persists is currently a coarse
// operator-facing budget (rate-limit window, alert window, timeout, CI-pending
// window) that operators write in Go-duration strings like "1h" or "30m", so
// sub-second precision is not meaningful. Round-trip tests pin this contract.
func durationToSec(d time.Duration) int64 {
	return int64(d / time.Second)
}

func secToDuration(s int64) time.Duration {
	return time.Duration(s) * time.Second
}
