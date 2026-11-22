package main

import (
	"strings"
	"testing"
)

// TestRunIssueRequiresTokenFile: the RunStore accepts only Pod-bound worker
// tokens (#1540), so run-issue fails at once, with a clear message, when the
// dispatcher gave it no RUNSTORE_TOKEN_FILE.
func TestRunIssueRequiresTokenFile(t *testing.T) {
	t.Setenv("RUNSTORE_ENDPOINT", "127.0.0.1:1")
	t.Setenv("RUNSTORE_TOKEN_FILE", "")
	cmd := newRunIssueCmd()
	cmd.SetArgs([]string{"--issue", "1"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "RUNSTORE_TOKEN_FILE is not set") {
		t.Fatalf("Execute: err = %v, want the RUNSTORE_TOKEN_FILE error", err)
	}
}
