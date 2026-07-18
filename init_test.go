package main

import (
	"strings"
	"testing"
)

// runInit drives the init command the way main() does for a real invocation,
// without constructing the full root command tree.
func runInit(args []string) error {
	cmd := newInitCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

// TestInitCmdReportsMigration pins the operator-facing message issue #839
// installs: any invocation of `agentloop init` — with or without a URL, with
// or without the legacy --out / --repo-data flags — must exit non-zero and
// direct the user to the Web UI. Regressing the wording (removing the issue
// number, the Web UI hint, etc.) would put operators back into the "unknown
// command" cliff the stub is here to avoid.
func TestInitCmdReportsMigration(t *testing.T) {
	cases := [][]string{
		{},
		{"https://github.com/guettli/agentloop"},
		{"--out", "repo", "--repo-data", "data", "https://github.com/guettli/agentloop"},
	}
	for _, args := range cases {
		err := runInit(args)
		if err == nil {
			t.Fatalf("runInit(%v) succeeded, want migration error", args)
		}
		msg := err.Error()
		for _, want := range []string{"issue #839", "Web UI", "config.yaml"} {
			if !strings.Contains(msg, want) {
				t.Errorf("runInit(%v) error missing %q; got: %v", args, want, err)
			}
		}
	}
}
