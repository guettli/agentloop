package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
)

// TestConfigImportRoundTrip is the acceptance test called out in issue #682:
// running `config import` on a loop/-shaped tree yields a DB whose LoadAll
// matches what LoadRepo produces for each subdirectory. If this passes, the
// file loader and the DB loader agree on every field the importer touches.
func TestConfigImportRoundTrip(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")

	var buf bytes.Buffer
	if err := configImport(context.Background(), &buf, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}

	// Re-load through the file loader and the DB and compare.
	want := loadAllFromDir(t, loopDir)
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	got, err := store.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("LoadAll count = %d, want %d", len(got), len(want))
	}
	sort.Slice(got, func(i, j int) bool { return got[i].Name < got[j].Name })
	sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
	for i := range want {
		// Dir round-trips through the DB, but the fixture's temp path is
		// different for the two loads only if we alter it — writeTwoLoopFixture
		// stores the same abs paths, so the equality holds field-for-field.
		sort.Slice(got[i].Prompts, func(a, b int) bool { return got[i].Prompts[a].Name < got[i].Prompts[b].Name })
		sort.Slice(want[i].Prompts, func(a, b int) bool { return want[i].Prompts[a].Name < want[i].Prompts[b].Name })
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("repo %q mismatch\nwant: %+v\ngot:  %+v", want[i].Name, want[i], got[i])
		}
	}
}

// TestConfigImportIsIdempotent runs the importer twice against the same tree
// and asserts the second run neither errors nor duplicates rows — the "name
// upsert" contract from #661 §4.
func TestConfigImportIsIdempotent(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")

	var buf bytes.Buffer
	for i := 0; i < 2; i++ {
		buf.Reset()
		if err := configImport(context.Background(), &buf, loopDir, dbPath); err != nil {
			t.Fatalf("configImport pass %d: %v", i, err)
		}
	}
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	repos, err := store.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(repos) != 2 {
		t.Fatalf("LoadAll count after two imports = %d, want 2", len(repos))
	}
}

// TestConfigImportMissingDir surfaces "no loops found" as a clear operator
// error rather than a silent success.
func TestConfigImportMissingDir(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	err := configImport(context.Background(), &bytes.Buffer{}, filepath.Join(t.TempDir(), "empty"), dbPath)
	if err == nil {
		t.Fatal("expected error when no loops are found")
	}
	if !strings.Contains(err.Error(), "no loops found") {
		t.Errorf("error should mention 'no loops found', got: %v", err)
	}
}

// TestConfigListShow drives the list/show paths against a real fixture so a
// future refactor of printRepo cannot silently drop a field the operator
// depends on to spot-check an import.
func TestConfigListShow(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}
	var listBuf bytes.Buffer
	if err := configList(context.Background(), &listBuf, dbPath); err != nil {
		t.Fatalf("configList: %v", err)
	}
	if !strings.Contains(listBuf.String(), "alpha") || !strings.Contains(listBuf.String(), "beta") {
		t.Errorf("list should surface both repo names, got:\n%s", listBuf.String())
	}
	var showBuf bytes.Buffer
	if err := configShow(context.Background(), &showBuf, dbPath, "alpha"); err != nil {
		t.Fatalf("configShow: %v", err)
	}
	s := showBuf.String()
	for _, want := range []string{"Repo:", "alpha", "RepoURL:", "Prompts"} {
		if !strings.Contains(s, want) {
			t.Errorf("show output missing %q; got:\n%s", want, s)
		}
	}
}

// TestConfigExportRoundTrips is the acceptance test called out in issue #687:
// `config export <dir>` writes a loop/*/ tree whose contents survive a
// subsequent `config import <dir>` unchanged. Together with the import round-
// trip test above, this pins the "the DB is the source of truth AND you can
// always get the file layout back" contract.
func TestConfigExportRoundTrips(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	// Give one of the repos an acpx-config on disk so the round-trip covers
	// the new schema-v2 column too.
	if err := os.WriteFile(filepath.Join(loopDir, "alpha", "acpx-config"),
		[]byte("agent: claude\nglobalArgs: [--approve-all]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Round 1: import -> export -> import again into a second DB.
	firstDB := filepath.Join(t.TempDir(), "first.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, firstDB); err != nil {
		t.Fatalf("first configImport: %v", err)
	}
	exportDir := t.TempDir()
	if err := configExport(context.Background(), &bytes.Buffer{}, exportDir, firstDB); err != nil {
		t.Fatalf("configExport: %v", err)
	}
	secondDB := filepath.Join(t.TempDir(), "second.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, exportDir, secondDB); err != nil {
		t.Fatalf("second configImport: %v", err)
	}

	// The two DBs must contain the same repos, field-for-field.
	firstStore, err := configdb.Open(firstDB)
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	defer func() { _ = firstStore.Close() }()
	secondStore, err := configdb.Open(secondDB)
	if err != nil {
		t.Fatalf("open second: %v", err)
	}
	defer func() { _ = secondStore.Close() }()
	firstRepos, err := firstStore.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("first LoadAll: %v", err)
	}
	secondRepos, err := secondStore.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("second LoadAll: %v", err)
	}
	if len(firstRepos) != len(secondRepos) {
		t.Fatalf("repo count mismatch: first=%d second=%d", len(firstRepos), len(secondRepos))
	}
	for i := range firstRepos {
		// Dir is the on-disk absolute path, which is different across the
		// two imports (they read from different temp dirs). Normalise so
		// the comparison focuses on the field surface `export` had to
		// reconstitute from the DB.
		firstRepos[i].Dir = ""
		secondRepos[i].Dir = ""
		for _, p := range firstRepos[i].Prompts {
			p.Path = ""
		}
		for _, p := range secondRepos[i].Prompts {
			p.Path = ""
		}
		sort.Slice(firstRepos[i].Prompts, func(a, b int) bool {
			return firstRepos[i].Prompts[a].Name < firstRepos[i].Prompts[b].Name
		})
		sort.Slice(secondRepos[i].Prompts, func(a, b int) bool {
			return secondRepos[i].Prompts[a].Name < secondRepos[i].Prompts[b].Name
		})
		if !reflect.DeepEqual(firstRepos[i], secondRepos[i]) {
			t.Errorf("repo %q mismatch after export→import round-trip\nfirst:  %+v\nsecond: %+v",
				firstRepos[i].Name, firstRepos[i], secondRepos[i])
		}
	}
}

// TestConfigExportRefusesToOverwrite pins the "safe by default" contract: a
// second `config export` into the same directory must not silently clobber
// the operator's edits; it errors and names the offending path.
func TestConfigExportRefusesToOverwrite(t *testing.T) {
	loopDir := writeTwoLoopFixture(t)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}
	out := t.TempDir()
	if err := configExport(context.Background(), &bytes.Buffer{}, out, dbPath); err != nil {
		t.Fatalf("first configExport: %v", err)
	}
	err := configExport(context.Background(), &bytes.Buffer{}, out, dbPath)
	if err == nil {
		t.Fatal("expected error on second export into the same dir, got nil")
	}
	if !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Errorf("error should mention 'refusing to overwrite', got: %v", err)
	}
}

// TestConfigShowMissing pins the "no such repo" error path so an operator
// running `config show typo` sees a clear message, not a generic DB error.
func TestConfigShowMissing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	// Open once so migrations run and the file exists.
	s, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s.Close()

	err = configShow(context.Background(), &bytes.Buffer{}, dbPath, "nope")
	if err == nil {
		t.Fatal("expected error when repo is missing")
	}
	if !strings.Contains(err.Error(), "no repo") {
		t.Errorf("error should mention the missing repo, got: %v", err)
	}
}

// TestResolveConfigDBPathXDG covers the fallback default outside a Pod: the
// path is derived from $XDG_CONFIG_HOME, matching the convention in
// internal/auth. Inside a Pod the /data/config.db path is asserted implicitly
// by the constant — no need to fake KUBERNETES_SERVICE_HOST in tests.
func TestResolveConfigDBPathXDG(t *testing.T) {
	if _, had := os.LookupEnv("KUBERNETES_SERVICE_HOST"); had {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	}
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	got, err := resolveConfigDBPath("")
	if err != nil {
		t.Fatalf("resolveConfigDBPath: %v", err)
	}
	want := filepath.Join(xdg, "agentloop", "config.db")
	if got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	// An explicit value wins over the default.
	got, err = resolveConfigDBPath("/tmp/explicit.db")
	if err != nil {
		t.Fatalf("resolveConfigDBPath explicit: %v", err)
	}
	if got != "/tmp/explicit.db" {
		t.Errorf("explicit path = %q, want /tmp/explicit.db", got)
	}
}

// writeTwoLoopFixture creates a loop/ tree with two repos ("alpha" and
// "beta"), each with one user prompt. Returns the loop dir path.
func writeTwoLoopFixture(t *testing.T) string {
	t.Helper()
	loopDir := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		repoDir := filepath.Join(loopDir, name)
		promptsDir := filepath.Join(repoDir, "prompts")
		if err := os.MkdirAll(promptsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := "" +
			"repoURL: https://github.com/guettli/" + name + "\n" +
			"usernames: [guettli]\n" +
			"defaultPrompts: false\n"
		if err := os.WriteFile(filepath.Join(repoDir, "config.yaml"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		// A minimal but valid prompt: front-matter declares all three labels
		// and the body is a single line. See internal/config/repo_test.go's
		// promptMD for the shape the parser accepts.
		body := "---\n" +
			"inputLabel: loop/" + name + "-plan\n" +
			"inProcessLabel: loop/" + name + "-plan-in-process\n" +
			"outputLabel: loop/" + name + "-plan-done\n" +
			"---\n" +
			"body for " + name
		if err := os.WriteFile(filepath.Join(promptsDir, "plan.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return loopDir
}

// loadAllFromDir is the file-loader analogue of Store.LoadAll: it globs
// loopDir/*/config.yaml and LoadRepo's each subdirectory. Used to assert the
// DB and file loaders agree on the shape of a well-formed loop tree.
func loadAllFromDir(t *testing.T, loopDir string) []*config.Repo {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(matches)
	var out []*config.Repo
	for _, m := range matches {
		repo, err := config.LoadRepo(filepath.Dir(m))
		if err != nil {
			t.Fatalf("LoadRepo %s: %v", m, err)
		}
		out = append(out, repo)
	}
	return out
}
