package configdb

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
)

// TestOpenMigratesToCurrent pins that a fresh file is migrated up to
// currentSchemaVersion, with schema_migration and PRAGMA user_version in
// agreement — the two ways operators may check the DB version must not
// diverge.
func TestOpenMigratesToCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	v, err := s.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if v != currentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", v, currentSchemaVersion)
	}
	var uv int
	if err := s.read.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if uv != currentSchemaVersion {
		t.Fatalf("PRAGMA user_version = %d, want %d", uv, currentSchemaVersion)
	}
}

// TestOpenIsIdempotent guards against a bug where the migration transaction
// re-runs on every Open and corrupts previously written rows.
func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = s2.Close() }()
	v, err := s2.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if v != currentSchemaVersion {
		t.Fatalf("schema version after reopen = %d, want %d", v, currentSchemaVersion)
	}
}

func TestMigrateRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.write.Exec(`UPDATE schema_migration SET version = ?`, currentSchemaVersion+1); err != nil {
		t.Fatalf("bump version: %v", err)
	}
	if err := migrate(s.write); err == nil {
		t.Fatal("migrate accepted a newer-than-supported schema; want error")
	}
	_ = s.Close()
}

// TestMigrateV5BackfillsParkingLabels pins that a store seeded before #1128
// (a prompt with a plain, non-loop/* route target and no declared parking
// labels) is made loadable by the v5 migration: the backfill derives the
// parking-label allowlist from the existing routes, so the stricter
// Prompt.Validate passes on the next LoadOne instead of tripping. loop/* and
// reserved-sentinel targets are excluded — they are transitions, not parking.
func TestMigrateV5BackfillsParkingLabels(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	// Persist a repo whose plan prompt routes backlog -> later (a plain parking
	// target) alongside loop/* and NeedSupervisor routes.
	repo := fullyPopulatedRepo()
	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	// Simulate a pre-v5 store: drop the parking-label table and rewind the
	// recorded schema version so migrate() re-applies schema_v5.sql (which
	// re-creates the table and backfills it from prompt_route). Rewinding to 4
	// also re-runs every later migration, so revert v6's column too (its
	// ADD COLUMN is not idempotent) — the re-migration re-adds it.
	if _, err := s.write.Exec(`DROP TABLE prompt_parking_label`); err != nil {
		t.Fatalf("drop parking table: %v", err)
	}
	if _, err := s.write.Exec(`ALTER TABLE prompt DROP COLUMN report_issue`); err != nil {
		t.Fatalf("drop report_issue column: %v", err)
	}
	// v7's additions are likewise not idempotent; revert them so the
	// re-migration re-adds them cleanly (issue #1209).
	if _, err := s.write.Exec(`ALTER TABLE repo DROP COLUMN repo_triggered_jobs`); err != nil {
		t.Fatalf("drop repo_triggered_jobs column: %v", err)
	}
	if _, err := s.write.Exec(`DROP TABLE repo_job_fingerprint`); err != nil {
		t.Fatalf("drop repo_job_fingerprint table: %v", err)
	}
	// v8 additions (issue #1213), likewise not idempotent.
	if _, err := s.write.Exec(`ALTER TABLE repo DROP COLUMN repo_job_service_account`); err != nil {
		t.Fatalf("drop repo_job_service_account column: %v", err)
	}
	if _, err := s.write.Exec(`DROP TABLE repo_job_allowed_registry`); err != nil {
		t.Fatalf("drop repo_job_allowed_registry table: %v", err)
	}
	// v9's ADD COLUMN is likewise not idempotent; revert it so the
	// re-migration re-adds it cleanly (issue #1047).
	if _, err := s.write.Exec(`ALTER TABLE repo DROP COLUMN repo_routing_enabled`); err != nil {
		t.Fatalf("drop repo_routing_enabled column: %v", err)
	}
	// v10's ADD COLUMN is likewise not idempotent; revert it so the
	// re-migration re-adds it cleanly (issue #976).
	if _, err := s.write.Exec(`ALTER TABLE repo DROP COLUMN max_issue_cost_usd`); err != nil {
		t.Fatalf("drop max_issue_cost_usd column: %v", err)
	}
	// v11's ADD COLUMN is likewise not idempotent; revert it so the
	// re-migration re-adds it cleanly (issue #746 follow-up).
	if _, err := s.write.Exec(`ALTER TABLE prompt DROP COLUMN pending_infra_timeout_sec`); err != nil {
		t.Fatalf("drop pending_infra_timeout_sec column: %v", err)
	}
	// v12's ADD COLUMN is likewise not idempotent; revert it so the
	// re-migration re-adds it cleanly (issue #1166).
	if _, err := s.write.Exec(`ALTER TABLE repo DROP COLUMN sre_alerts_enabled`); err != nil {
		t.Fatalf("drop sre_alerts_enabled column: %v", err)
	}
	// v13's CREATE TABLE is likewise not idempotent; drop it so the
	// re-migration re-creates it cleanly (per-repo preflight commands).
	if _, err := s.write.Exec(`DROP TABLE repo_preflight_command`); err != nil {
		t.Fatalf("drop repo_preflight_command table: %v", err)
	}
	// v14's ADD COLUMNs are likewise not idempotent; revert them so the
	// re-migration re-adds them cleanly (issue #1373).
	if _, err := s.write.Exec(`ALTER TABLE prompt DROP COLUMN tool`); err != nil {
		t.Fatalf("drop tool column: %v", err)
	}
	if _, err := s.write.Exec(`ALTER TABLE prompt DROP COLUMN reviews_pr`); err != nil {
		t.Fatalf("drop reviews_pr column: %v", err)
	}
	if _, err := s.write.Exec(`ALTER TABLE prompt DROP COLUMN max_review_cycles`); err != nil {
		t.Fatalf("drop max_review_cycles column: %v", err)
	}
	// v15's CREATE TABLE is likewise not idempotent (agentloop#1516 C3).
	if _, err := s.write.Exec(`DROP TABLE webui_object`); err != nil {
		t.Fatalf("drop webui_object table: %v", err)
	}
	if _, err := s.write.Exec(`UPDATE schema_migration SET version = 4`); err != nil {
		t.Fatalf("rewind version: %v", err)
	}
	if err := migrate(s.write); err != nil {
		t.Fatalf("migrate to v5: %v", err)
	}

	rows, err := s.read.QueryContext(ctx,
		`SELECT label FROM prompt_parking_label WHERE repo_name = ? AND prompt_name = ? ORDER BY ordinal`,
		repo.Name, "plan",
	)
	if err != nil {
		t.Fatalf("query parking labels: %v", err)
	}
	got, err := scanStrings(rows)
	if err != nil {
		t.Fatalf("scan parking labels: %v", err)
	}
	if len(got) != 1 || got[0] != "later" {
		t.Fatalf("backfilled parking labels = %v, want [later] (loop/* and sentinels excluded)", got)
	}

	// The whole repo must load cleanly again: without the backfill the stored
	// backlog -> later route would fail the stricter Prompt.Validate.
	if _, err := s.LoadOne(ctx, repo.Name); err != nil {
		t.Fatalf("LoadOne after v5 backfill: %v", err)
	}
}

// TestExpectedTablesExist enumerates the tables listed in the issue so a
// future refactor of schema_v1.sql cannot silently drop one.
func TestExpectedTablesExist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	want := []string{
		"schema_migration",
		"repo",
		"repo_username",
		"repo_exclusion_label",
		"repo_supervisor_notify_url",
		"prompt",
		"prompt_route",
		"prompt_parking_label",
	}
	for _, tbl := range want {
		var name string
		err := s.read.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl,
		).Scan(&name)
		if err != nil {
			t.Errorf("table %q missing: %v", tbl, err)
		}
	}
}

// TestLoadOneMissingRepo guards ErrNotFound so callers can distinguish a
// missing repo from a genuine store failure.
func TestLoadOneMissingRepo(t *testing.T) {
	s := openStore(t)
	_, err := s.LoadOne(context.Background(), "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got: %v", err)
	}
}

// TestRoundTripAllFields is the acceptance test called out in the issue:
// every field on config.Config and config.Prompt survives an Upsert -> LoadOne
// cycle unchanged.
func TestRoundTripAllFields(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	original := fullyPopulatedRepo()
	if err := s.UpsertRepo(ctx, original); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	got, err := s.LoadOne(ctx, original.Name)
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	sort.Slice(got.Prompts, func(i, j int) bool { return got.Prompts[i].Name < got.Prompts[j].Name })
	sort.Slice(original.Prompts, func(i, j int) bool { return original.Prompts[i].Name < original.Prompts[j].Name })
	if !reflect.DeepEqual(got, original) {
		t.Fatalf("round-trip mismatch\nwant: %+v\ngot:  %+v", original, got)
	}
}

// TestRoundTripDurationEdges pins the store's "seconds are the wire format"
// contract: whole-second durations survive, and sub-second values are
// truncated (durationToSec / secToDuration are the only place this precision
// choice lives, so the test guards against a silent format change).
func TestRoundTripDurationEdges(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	repo := fullyPopulatedRepo()
	repo.Config.RateLimitWindow = 90 * time.Second
	repo.Config.IdleAlertWindow = 0
	repo.Config.StuckAlertWindow = 24 * time.Hour
	// Sub-second component is intentionally lossy.
	repo.Prompts[0].Timeout = 45*time.Minute + 500*time.Millisecond
	repo.Prompts[0].CIPendingTimeout = 10 * time.Minute
	repo.Prompts[0].PendingInfraTimeout = 2 * time.Minute

	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	got, err := s.LoadOne(ctx, repo.Name)
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if got.Config.RateLimitWindow != 90*time.Second {
		t.Errorf("RateLimitWindow = %s, want 90s", got.Config.RateLimitWindow)
	}
	if got.Config.IdleAlertWindow != 0 {
		t.Errorf("IdleAlertWindow = %s, want 0", got.Config.IdleAlertWindow)
	}
	if got.Config.StuckAlertWindow != 24*time.Hour {
		t.Errorf("StuckAlertWindow = %s, want 24h", got.Config.StuckAlertWindow)
	}
	sort.Slice(got.Prompts, func(i, j int) bool { return got.Prompts[i].Name < got.Prompts[j].Name })
	if got.Prompts[0].Timeout != 45*time.Minute {
		t.Errorf("Timeout = %s, want 45m0s (sub-second truncated)", got.Prompts[0].Timeout)
	}
	if got.Prompts[0].CIPendingTimeout != 10*time.Minute {
		t.Errorf("CIPendingTimeout = %s, want 10m", got.Prompts[0].CIPendingTimeout)
	}
	if got.Prompts[0].PendingInfraTimeout != 2*time.Minute {
		t.Errorf("PendingInfraTimeout = %s, want 2m", got.Prompts[0].PendingInfraTimeout)
	}
}

// TestRoundTripPromptBody covers the markdown-body payload: multiline text,
// unicode, and embedded quotes must all pass through unmangled.
func TestRoundTripPromptBody(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	body := "Line one — with an em-dash.\n" +
		"Line two has \"quotes\" and 'apostrophes'.\n" +
		"Line three has a code fence:\n" +
		"```go\nfmt.Println(\"hi\")\n```\n" +
		"Trailing snowflake ❄️"
	repo := minimalRepo("with-body")
	repo.Prompts[0].Body = body

	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	got, err := s.LoadOne(ctx, repo.Name)
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if got.Prompts[0].Body != body {
		t.Fatalf("body mismatch:\nwant: %q\ngot:  %q", body, got.Prompts[0].Body)
	}
}

// TestUpsertReplacesEverything verifies the "full replace" contract:
// re-upserting a repo with a shorter list of usernames / prompts / routes
// leaves no orphaned rows from the previous version.
func TestUpsertReplacesEverything(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	full := fullyPopulatedRepo()
	if err := s.UpsertRepo(ctx, full); err != nil {
		t.Fatalf("first UpsertRepo: %v", err)
	}
	small := minimalRepo(full.Name)
	if err := s.UpsertRepo(ctx, small); err != nil {
		t.Fatalf("second UpsertRepo: %v", err)
	}
	got, err := s.LoadOne(ctx, full.Name)
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if len(got.Config.Usernames) != 1 || got.Config.Usernames[0] != "guettli" {
		t.Errorf("Usernames = %v, want [guettli] (previous full list must be gone)", got.Config.Usernames)
	}
	if len(got.Config.BotUsernames) != 0 {
		t.Errorf("BotUsernames = %v, want empty", got.Config.BotUsernames)
	}
	if len(got.Config.ExclusionLabels) != 0 {
		t.Errorf("ExclusionLabels = %v, want empty", got.Config.ExclusionLabels)
	}
	if len(got.Config.SupervisorNotifyURLs) != 0 {
		t.Errorf("SupervisorNotifyURLs = %v, want empty", got.Config.SupervisorNotifyURLs)
	}
	if len(got.Prompts) != 1 {
		t.Errorf("Prompts count = %d, want 1", len(got.Prompts))
	} else if len(got.Prompts[0].Routes) != 0 {
		t.Errorf("Routes on shrunk prompt = %v, want empty", got.Prompts[0].Routes)
	}
}

// TestDeleteRepoCascades pins the ON DELETE CASCADE fan-out: after
// DeleteRepo every side-table row for the repo is gone.
func TestDeleteRepoCascades(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	repo := fullyPopulatedRepo()
	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	if err := s.DeleteRepo(ctx, repo.Name); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	tables := []string{
		"repo", "repo_username", "repo_exclusion_label",
		"repo_supervisor_notify_url", "prompt", "prompt_route",
	}
	for _, tbl := range tables {
		var n int
		if err := s.read.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if n != 0 {
			t.Errorf("%s still holds %d rows after DeleteRepo; ON DELETE CASCADE not fanning out", tbl, n)
		}
	}
	// Delete of a missing name is a no-op, not an error.
	if err := s.DeleteRepo(ctx, "no-such-name"); err != nil {
		t.Errorf("DeleteRepo of missing name errored: %v", err)
	}
}

// TestLoadAllSorted covers the "stable iteration order" contract: LoadAll
// sorts by name, so callers do not need to re-sort.
func TestLoadAllSorted(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	for _, name := range []string{"zeta", "alpha", "mu"} {
		r := minimalRepo(name)
		if err := s.UpsertRepo(ctx, r); err != nil {
			t.Fatalf("UpsertRepo %q: %v", name, err)
		}
	}
	all, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	got := make([]string, 0, len(all))
	for _, r := range all {
		got = append(got, r.Name)
	}
	want := []string{"alpha", "mu", "zeta"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("LoadAll order = %v, want %v", got, want)
	}
}

// TestUpsertRejectsInvalidRepo guards the "validate before write" contract.
// A malformed repo must be rejected so a partially-written transaction
// cannot leave rows behind.
func TestUpsertRejectsInvalidRepo(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	bad := minimalRepo("bad")
	bad.Config.Usernames = nil // Usernames is required and must not be empty.

	if err := s.UpsertRepo(ctx, bad); err == nil {
		t.Fatal("UpsertRepo accepted an invalid repo; want validation error")
	}
	// The pre-flight validation runs BEFORE the transaction is opened, so
	// the store must still be empty.
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM repo`).Scan(&n); err != nil {
		t.Fatalf("count repo: %v", err)
	}
	if n != 0 {
		t.Errorf("repo table = %d rows after failed UpsertRepo, want 0", n)
	}
}

// TestEditSectionRoundTrip mirrors the LoadOne → mutate → UpsertRepo → LoadOne
// pattern the Web UI's /api/v1/repos edit handlers use (issue #684). It pins
// the "next tick sees the update" acceptance criterion at the store layer:
// a single section can be mutated without disturbing the others.
func TestEditSectionRoundTrip(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	orig := fullyPopulatedRepo()
	if err := s.UpsertRepo(ctx, orig); err != nil {
		t.Fatalf("seed UpsertRepo: %v", err)
	}

	// PATCH-style edit: reload, mutate one section, re-upsert.
	loaded, err := s.LoadOne(ctx, orig.Name)
	if err != nil {
		t.Fatalf("LoadOne pre-edit: %v", err)
	}
	loaded.Config.WorkerImage = "ghcr.io/example/edited:v1"
	loaded.Config.Devcontainer = true
	if err := s.UpsertRepo(ctx, loaded); err != nil {
		t.Fatalf("edit UpsertRepo: %v", err)
	}

	// Reload again and confirm ONLY the edited section changed — the identity
	// / alerts / webhook fields must survive the section rewrite untouched so
	// the tick engine does not observe an ambient rollback.
	got, err := s.LoadOne(ctx, orig.Name)
	if err != nil {
		t.Fatalf("LoadOne post-edit: %v", err)
	}
	if got.Config.WorkerImage != "ghcr.io/example/edited:v1" {
		t.Errorf("WorkerImage = %q, want the edited value", got.Config.WorkerImage)
	}
	if !got.Config.Devcontainer {
		t.Errorf("Devcontainer = false, want true after the edit")
	}
	if !reflect.DeepEqual(got.Config.Usernames, orig.Config.Usernames) {
		t.Errorf("Usernames drifted across the section edit: got %v want %v",
			got.Config.Usernames, orig.Config.Usernames)
	}
	if !reflect.DeepEqual(got.Config.SupervisorNotifyURLs, orig.Config.SupervisorNotifyURLs) {
		t.Errorf("SupervisorNotifyURLs drifted: got %v want %v",
			got.Config.SupervisorNotifyURLs, orig.Config.SupervisorNotifyURLs)
	}
	if !reflect.DeepEqual(got.Config.PreflightCommands, orig.Config.PreflightCommands) {
		t.Errorf("PreflightCommands drifted: got %v want %v",
			got.Config.PreflightCommands, orig.Config.PreflightCommands)
	}
	if got.Config.WebhookSecret != orig.Config.WebhookSecret {
		t.Errorf("WebhookSecret drifted: got %q want %q",
			got.Config.WebhookSecret, orig.Config.WebhookSecret)
	}
}

// TestPromptEditRoundTrip is the prompt-shaped sibling of
// TestEditSectionRoundTrip: the LoadOne → mutate one prompt → UpsertRepo →
// LoadOne pattern the Web UI's /api/v1/repos/{name}/prompts handlers use
// (issue #685). Mutating one prompt must not disturb the others, and the
// prompt-level Prompt.Validate rules must trip inside UpsertRepo (not later
// during LoadOne) so a malformed edit surfaces as a 400 at write time.
func TestPromptEditRoundTrip(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	orig := fullyPopulatedRepo()
	if err := s.UpsertRepo(ctx, orig); err != nil {
		t.Fatalf("seed UpsertRepo: %v", err)
	}

	// Edit the "plan" prompt's body + one budget; the "code" prompt should
	// survive the section rewrite untouched.
	loaded, err := s.LoadOne(ctx, orig.Name)
	if err != nil {
		t.Fatalf("LoadOne pre-edit: %v", err)
	}
	for _, p := range loaded.Prompts {
		if p.Name == "plan" {
			p.Body = "# Plan\n\nEdited via the Web UI."
			p.MaxRestarts = 9
		}
	}
	if err := s.UpsertRepo(ctx, loaded); err != nil {
		t.Fatalf("edit UpsertRepo: %v", err)
	}

	// Reload and confirm the "plan" body/budget changed but "code" did not.
	got, err := s.LoadOne(ctx, orig.Name)
	if err != nil {
		t.Fatalf("LoadOne post-edit: %v", err)
	}
	sort.Slice(got.Prompts, func(i, j int) bool { return got.Prompts[i].Name < got.Prompts[j].Name })
	sort.Slice(orig.Prompts, func(i, j int) bool { return orig.Prompts[i].Name < orig.Prompts[j].Name })
	// orig.Prompts sorted: code (0), plan (1)
	if got.Prompts[1].Name != "plan" {
		t.Fatalf("Prompts[1].Name = %q, want plan", got.Prompts[1].Name)
	}
	if got.Prompts[1].Body != "# Plan\n\nEdited via the Web UI." {
		t.Errorf("plan body = %q, want the edited value", got.Prompts[1].Body)
	}
	if got.Prompts[1].MaxRestarts != 9 {
		t.Errorf("plan MaxRestarts = %d, want 9", got.Prompts[1].MaxRestarts)
	}
	if !reflect.DeepEqual(got.Prompts[0], orig.Prompts[0]) {
		t.Errorf("code prompt drifted after editing plan:\nwant: %+v\ngot:  %+v", orig.Prompts[0], got.Prompts[0])
	}
}

// TestCreateRepoPersists is the acceptance test for the "new repo" store
// helper: CreateRepo writes a fresh row that LoadOne can round-trip.
func TestCreateRepoPersists(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	repo := minimalRepo("fresh")
	if err := s.CreateRepo(ctx, repo); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	got, err := s.LoadOne(ctx, repo.Name)
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if got.Name != "fresh" || got.Config.RepoURL != repo.Config.RepoURL {
		t.Errorf("round-trip mismatch: got=%+v", got)
	}
}

// TestCreateRepoRejectsDuplicate pins the "no silent clobber" contract that
// makes CreateRepo distinct from UpsertRepo (issue #686): a second create
// with the same name errors with ErrAlreadyExists instead of overwriting.
func TestCreateRepoRejectsDuplicate(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	first := minimalRepo("dupe")
	first.Config.WorkerImage = "ghcr.io/example/first:v1"
	if err := s.CreateRepo(ctx, first); err != nil {
		t.Fatalf("first CreateRepo: %v", err)
	}
	second := minimalRepo("dupe")
	second.Config.WorkerImage = "ghcr.io/example/second:v2"
	err := s.CreateRepo(ctx, second)
	if !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second CreateRepo: err=%v, want ErrAlreadyExists", err)
	}
	// The row on disk must still be the FIRST version — the duplicate call
	// must not silently clobber it.
	got, err := s.LoadOne(ctx, "dupe")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if got.Config.WorkerImage != "ghcr.io/example/first:v1" {
		t.Errorf("WorkerImage = %q, want the first version — duplicate CreateRepo overwrote the row",
			got.Config.WorkerImage)
	}
}

// TestCreateRepoRejectsInvalid guards the "validate before write" contract
// on CreateRepo the same way TestUpsertRejectsInvalidRepo does for UpsertRepo:
// a malformed input must not leave rows behind.
func TestCreateRepoRejectsInvalid(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	bad := minimalRepo("bad-create")
	bad.Config.Usernames = nil
	if err := s.CreateRepo(ctx, bad); err == nil {
		t.Fatal("CreateRepo accepted an invalid repo; want validation error")
	}
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM repo`).Scan(&n); err != nil {
		t.Fatalf("count repo: %v", err)
	}
	if n != 0 {
		t.Errorf("repo table = %d rows after failed CreateRepo, want 0", n)
	}
}

// TestUpsertRejectsInvalidPrompt guards the store's "validate before write"
// contract for prompts too (not just Config / Repo). A bad prompt must be
// rejected BEFORE the transaction is opened so a partially-written commit
// cannot leave rows behind.
func TestUpsertRejectsInvalidPrompt(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	bad := minimalRepo("bad-prompt")
	bad.Prompts[0].Body = "" // Prompt.Validate rejects an empty body.
	if err := s.UpsertRepo(ctx, bad); err == nil {
		t.Fatal("UpsertRepo accepted an invalid prompt; want validation error")
	}
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM repo`).Scan(&n); err != nil {
		t.Fatalf("count repo: %v", err)
	}
	if n != 0 {
		t.Errorf("repo table = %d rows after failed UpsertRepo, want 0", n)
	}
}

// TestConcurrentReadersAndWriter exercises the read/write split: many
// goroutines read concurrently through the read pool while writers funnel
// through the single-connection write handle. It must run clean under -race
// and, in particular, must never surface "database is locked" — the read pool
// gives readers real concurrency and the single writer keeps writes serialised
// by construction (issue #1016).
//
// Readers only ever touch an immutable "stable-*" set so a read never races a
// delete into a spurious ErrNotFound; writers churn "churn-<w>" repos that no
// reader looks at, so the only thing being probed is contention on the pool,
// not LoadOne's (deliberately non-snapshot) multi-statement reads.
func TestConcurrentReadersAndWriter(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	const stable = 5
	stableNames := make([]string, stable)
	for i := range stableNames {
		stableNames[i] = fmt.Sprintf("stable-%d", i)
		if err := s.UpsertRepo(ctx, minimalRepo(stableNames[i])); err != nil {
			t.Fatalf("seed UpsertRepo: %v", err)
		}
	}

	const workers = 12
	const iterations = 40
	errs := make(chan error, workers*iterations)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for it := range iterations {
				if w%3 == 0 {
					// Writer: churn a repo owned by this goroutine so its
					// upsert/delete never collides with another writer's name
					// and never appears in a reader's LoadOne.
					name := fmt.Sprintf("churn-%d", w)
					if err := s.UpsertRepo(ctx, minimalRepo(name)); err != nil {
						errs <- fmt.Errorf("UpsertRepo: %w", err)
					}
					if err := s.DeleteRepo(ctx, name); err != nil {
						errs <- fmt.Errorf("DeleteRepo: %w", err)
					}
					continue
				}
				// Reader: load one of the immutable stable repos.
				if _, err := s.LoadOne(ctx, stableNames[it%stable]); err != nil {
					errs <- fmt.Errorf("LoadOne: %w", err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent op failed: %v", err)
	}
}

// openStore is a tiny helper that opens a fresh store in a t.TempDir and
// registers a Close on cleanup.
func openStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// minimalRepo builds a repo with just the required fields set. Used by tests
// that focus on a single behaviour (delete cascade, order stability) instead
// of the full field surface.
func minimalRepo(name string) *config.Repo {
	return &config.Repo{
		Name: name,
		Dir:  "/tmp/" + name,
		Config: &config.Config{
			RepoURL:          "https://github.com/guettli/agentloop",
			Usernames:        []string{"guettli"},
			HeadBranch:       config.DefaultHeadBranch,
			RateLimitWindow:  config.DefaultRateLimitWindow,
			RateLimitMax:     config.DefaultRateLimitMax,
			DefaultPrompts:   true,
			IdleAlertWindow:  config.DefaultIdleAlertWindow,
			StuckAlertWindow: config.DefaultStuckAlertWindow,
		},
		Prompts: []*config.Prompt{
			validPrompt("plan"),
		},
		Builtin: map[string]bool{},
	}
}

// fullyPopulatedRepo builds a repo with EVERY field on config.Config and at
// least one prompt with EVERY field on config.Prompt set to a
// distinguishable non-default value. This is the acceptance-test fixture.
func fullyPopulatedRepo() *config.Repo {
	planPrompt := &config.Prompt{
		Name:                        "plan",
		Path:                        "/some/loops/all/prompts/plan.md",
		InputLabel:                  "loop/plan",
		InProcessLabel:              "loop/plan-in-process",
		OutputLabel:                 "loop/plan-done",
		QuestionsLabel:              "loop/plan-questions",
		OpenOnly:                    true,
		Concurrency:                 2,
		Timeout:                     45 * time.Minute,
		MaxRestarts:                 4,
		MaxInfraRetries:             6,
		MaxTimeouts:                 5,
		CIGateLabel:                 "",
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		MaxIssueUpdates:             7,
		MaxPRFeedback:               8,
		CIPassLabel:                 "",
		AutoMergeLabel:              "",
		WaitingForReviewLabel:       "",
		MergeMethod:                 "squash",
		MaxConflictFixes:            2,
		MergeFixConcurrency:         3,
		MaxUnknownMergeabilityPolls: 9,
		Routes: map[string]string{
			"escalate":   config.SupervisorLabel,
			"code-ready": "loop/code",
			"backlog":    "later",
		},
		ParkingLabels:   []string{"later"},
		UpdateIssueBody: true,
		Body:            "# Plan\n\nDo the thing.",
	}
	codePrompt := &config.Prompt{
		Name:                        "code",
		Path:                        "/some/loops/all/prompts/code.md",
		InputLabel:                  "loop/code",
		InProcessLabel:              "loop/code-in-process",
		OutputLabel:                 "loop/code-done",
		OpenOnly:                    true,
		Concurrency:                 1,
		Timeout:                     2 * time.Hour,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		CIGateLabel:                 "loop/code-ci-pending",
		MaxCIFixes:                  2,
		CIPendingTimeout:            15 * time.Minute,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               config.DefaultMaxPRFeedback,
		CIPassLabel:                 "loop/code",
		AutoMergeLabel:              config.DefaultAutoMergeLabel,
		WaitingForReviewLabel:       config.DefaultWaitingForReviewLabel,
		MergeMethod:                 "rebase",
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Routes:                      nil,
		UpdateIssueBody:             false,
		ReportIssue:                 true,
		Body:                        "# Code\n\nImplement the plan.",
	}
	// The review prompt is the fixture's carrier for the v14 columns: it is the
	// only shape that sets Tool (a per-phase agent override) and ReviewsPR
	// (subject is the code PR, not the issue) — issue #1373.
	reviewPrompt := &config.Prompt{
		Name:                        "review",
		Path:                        "/some/loops/all/prompts/review.md",
		InputLabel:                  "loop/review",
		InProcessLabel:              "loop/review-in-process",
		OutputLabel:                 "loop/review-done",
		OpenOnly:                    true,
		Concurrency:                 1,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               0,
		MergeMethod:                 config.DefaultMergeMethod,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Routes: map[string]string{
			"approve":           "loop/code-done",
			"changes-requested": "loop/code",
			"blocked":           config.SupervisorLabel,
		},
		Tool:            "gemini",
		ReviewsPR:       true,
		MaxReviewCycles: 3,
		Body:            "# Review\n\nReview the PR.",
	}
	return &config.Repo{
		Name: "everyfield",
		Dir:  "/some/loops/all",
		Config: &config.Config{
			RepoURL:              "https://github.com/guettli/agentloop",
			Usernames:            []string{"guettli", "alice"},
			BotUsernames:         []string{"forgejo-actions", "gitea-actions"},
			BotUsername:          "agentloop-bot",
			ExclusionLabels:      []string{"skip", "duplicate"},
			HeadBranch:           "main",
			PreflightCommands:    []string{"task analyze --help", "dart --version"},
			RateLimitWindow:      2 * time.Hour,
			RateLimitMax:         42,
			MaxIssueCostUSD:      12.5,
			DefaultPrompts:       false,
			SupervisorNotifyURLs: []string{"smtp://user:pass@smtp.example.com:587/?from=a@example.com&to=b@example.com"},
			IdleAlertWindow:      3 * time.Hour,
			StuckAlertWindow:     45 * time.Minute,
			WebhookSecret:        "this-secret-is-long-enough",
			WorkerImage:          "ghcr.io/guettli/agentloop-dev:latest",
			Devcontainer:         true,
			Chat: config.ChatConfig{
				Enabled:       true,
				QuestionRoute: "question",
				Retention:     720 * time.Hour,
			},
			RepoTriggeredJobs: true,
			ApprovedJobHashes: map[string]string{
				"dns-sync": "0123456789abcdef0123456789abcdef",
				"backup":   "fedcba9876543210fedcba9876543210",
			},
			RepoJobServiceAccount:    "restricted-runner",
			RepoJobAllowedRegistries: []string{"reg.example.com/", "ghcr.io/guettli/"},
			RepoRoutingEnabled:       true,
			SREAlertsEnabled:         true,
		},
		Prompts: []*config.Prompt{codePrompt, planPrompt, reviewPrompt},
		Builtin: map[string]bool{"code": true},
		AcpxConfigYAML: "agent: claude\nglobalArgs: [--approve-all]\n" +
			"tools:\n  - {name: gemini, label: ai/gemini, agent: gemini}\n",
	}
}

// validPrompt returns a minimal prompt that passes p.Validate() and does not
// collide with any other prompt fixture in this package.
func validPrompt(name string) *config.Prompt {
	base := "loop/" + name
	return &config.Prompt{
		Name:                        name,
		Path:                        "/tmp/" + name + ".md",
		InputLabel:                  base,
		InProcessLabel:              base + config.InProcessSuffix,
		OutputLabel:                 base + config.DoneSuffix,
		OpenOnly:                    true,
		Concurrency:                 config.DefaultConcurrency,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               config.DefaultMaxPRFeedback,
		MergeMethod:                 config.DefaultMergeMethod,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Body:                        "body for " + name,
	}
}
