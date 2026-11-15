package main

import "testing"

func TestRunEnvbuilderBuildExitCode(t *testing.T) {
	if code := runEnvbuilderBuild([]string{"--", "sh", "-c", "exit 3"}); code != 3 {
		t.Errorf("code = %d, want the child's 3", code)
	}
	if code := runEnvbuilderBuild([]string{"--"}); code != 2 {
		t.Errorf("no command: code = %d, want 2", code)
	}
}
