package main

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Renovate reads the FIRST config file it finds, and renovate.json beats
// renovate.json5. From 2026-08-29 to 2026-11-17 both files existed, so the
// commented renovate.json5 was silently ignored. Keep exactly one.
func TestRenovateSingleConfigFile(t *testing.T) {
	for _, f := range []string{"renovate.json", ".renovaterc", ".renovaterc.json", ".renovaterc.json5", ".github/renovate.json", ".github/renovate.json5", ".gitlab/renovate.json", ".gitlab/renovate.json5"} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s exists: Renovate would read it instead of renovate.json5", f)
		}
	}
	if _, err := os.Stat("renovate.json5"); err != nil {
		t.Errorf("renovate.json5: %v", err)
	}
}

// DAGGER_VERSION pins the Dagger CLI (and so the engine CI provisions). Renovate bumps it
// via the `# renovate:` comment directly above DAGGER_VERSION and the
// "dagger lock-step" rule (semver versioning for -beta.N, an allowedVersions
// filter against the registry's -gpu tags, never automerged, last rule).
func TestRenovateDaggerLockStep(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/dagger.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*# renovate: datasource=github-tags depName=dagger/dagger versioning=semver extractVersion=\S+\n\s*DAGGER_VERSION: "[^"]+"`).Match(b) {
		t.Error(".github/workflows/dagger.yml: DAGGER_VERSION needs the `# renovate: datasource=github-tags depName=dagger/dagger versioning=semver extractVersion=...` comment on the line directly above it")
	}

	b, err = os.ReadFile("renovate.json5")
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(b)
	i := strings.Index(cfg, `groupName: "dagger lock-step"`)
	if i < 0 {
		t.Fatal(`renovate.json5: no packageRule with groupName "dagger lock-step"`)
	}
	start := strings.LastIndex(cfg[:i], "\n    {")
	end := strings.Index(cfg[i:], "\n    },")
	if start < 0 || end < 0 {
		t.Fatal("renovate.json5: cannot delimit the dagger lock-step rule")
	}
	rule := cfg[start : i+end]
	for _, want := range []string{`"dagger/dagger"`, `versioning: "semver"`, `allowedVersions:`, `automerge: false`} {
		if !strings.Contains(rule, want) {
			t.Errorf("dagger lock-step rule lacks %s", want)
		}
	}
	if !regexp.MustCompile(`^\s*\n  \],`).MatchString(cfg[i+end+len("\n    },"):]) {
		t.Error("the dagger lock-step rule must be the LAST packageRule, so no later rule overrides it")
	}
	if !strings.Contains(cfg, `fileMatch: ["^\\.github/workflows/dagger\\.yml$"]`) {
		t.Error("renovate.json5: no regex customManager reads .github/workflows/dagger.yml")
	}
}

// Every client of the shared Dagger engine runs a 1.0 CLI (2026-11-18), which
// selects the engine with DAGGER_ENGINE; the old runner-host variable is a
// deprecated fallback. Lines that say "deprecated" may still name it.
func TestNoDeprecatedDaggerRunnerHost(t *testing.T) {
	old := "_EXPERIMENTAL_DAGGER_" + "RUNNER_HOST" // split so this file does not match itself
	out, err := exec.Command("git", "grep", "-n", "-F", old).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return
		}
		t.Fatalf("git grep: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if !strings.Contains(strings.ToLower(line), "deprecated") {
			t.Errorf("%s: use DAGGER_ENGINE (the Dagger 1.0 name)", line)
		}
	}
}
