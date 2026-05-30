package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadValid(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames:
  - guettli
  - alice
exclusionLabels:
  - NeedSupervisor
headBranch: develop
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.RepoURL != "https://github.com/guettli/agentloop" {
		t.Errorf("RepoURL = %q", c.RepoURL)
	}
	if len(c.Usernames) != 2 {
		t.Errorf("Usernames = %v", c.Usernames)
	}
	if c.HeadBranch != "develop" {
		t.Errorf("HeadBranch = %q", c.HeadBranch)
	}
	if len(c.ExclusionLabels) != 1 || c.ExclusionLabels[0] != "NeedSupervisor" {
		t.Errorf("ExclusionLabels = %v", c.ExclusionLabels)
	}
}

func TestHeadBranchDefault(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.HeadBranch != DefaultHeadBranch {
		t.Errorf("HeadBranch = %q, want %q", c.HeadBranch, DefaultHeadBranch)
	}
}

func TestUnknownFieldFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
bogusField: 42
`)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for unknown field, got nil")
	}
	if !strings.Contains(err.Error(), "bogusField") {
		t.Errorf("error should mention the unknown field, got: %v", err)
	}
}

func TestMissingRepoURLFails(t *testing.T) {
	path := writeTemp(t, `
usernames: [guettli]
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "repoURL") {
		t.Fatalf("expected repoURL error, got: %v", err)
	}
}

func TestMissingUsernamesFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "usernames") {
		t.Fatalf("expected usernames error, got: %v", err)
	}
}

func TestEmptyUsernameFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames:
  - guettli
  - ""
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "usernames[1]") {
		t.Fatalf("expected empty-username error, got: %v", err)
	}
}
