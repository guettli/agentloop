package repotrigger

import (
	"os"
	"path/filepath"
	"testing"
)

func writeJob(t *testing.T, root, name, content string) {
	t.Helper()
	dir := filepath.Join(root, JobsDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const validJob = `
name: dns-sync
on:
  paths:
    - "dns/**"
  branches:
    - main
retry: 30m
job:
  restartPolicy: Never
  containers:
    - name: run
      image: reg.example.com/dns-sync:1
`

func TestScanValid(t *testing.T) {
	root := t.TempDir()
	writeJob(t, root, "dns.yaml", validJob)
	got, err := Scan(root)
	if err != nil {
		t.Fatalf("scan err: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d configs", len(got))
	}
	if got[0].Job.Name != "dns-sync" {
		t.Errorf("name = %q", got[0].Job.Name)
	}
	if got[0].Path != filepath.Join(JobsDir, "dns.yaml") {
		t.Errorf("path = %q", got[0].Path)
	}
	d, err := got[0].Job.RetryDuration()
	if err != nil || d.Minutes() != 30 {
		t.Errorf("retry = %v (%v)", d, err)
	}
}

func TestScanMissingDirIsEmpty(t *testing.T) {
	got, err := Scan(t.TempDir())
	if err != nil || got != nil {
		t.Fatalf("want empty, got %v / %v", got, err)
	}
}

func TestScanSkipsInvalidButKeepsValid(t *testing.T) {
	root := t.TempDir()
	writeJob(t, root, "good.yaml", validJob)
	writeJob(t, root, "bad.yaml", "name: Bad_Name\non:\n  paths: []\n")
	got, err := Scan(root)
	if err == nil {
		t.Fatal("expected an error naming the bad file")
	}
	if len(got) != 1 || got[0].Job.Name != "dns-sync" {
		t.Fatalf("valid config not returned: %+v", got)
	}
}

func TestValidate(t *testing.T) {
	bad := []RepoTriggeredJob{
		{Name: "UPPER", On: On{Paths: []string{"a"}}, Job: map[string]any{"containers": []any{}}},
		{Name: "ok", On: On{Paths: nil}, Job: map[string]any{"containers": []any{}}},
		{Name: "ok", On: On{Paths: []string{"a"}}, Retry: "notaduration", Job: map[string]any{"containers": []any{}}},
		{Name: "ok", On: On{Paths: []string{"a"}}, Job: map[string]any{}}, // no containers
	}
	for i, j := range bad {
		if err := j.Validate(); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
}
