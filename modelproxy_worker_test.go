package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/k8s"
)

// clearModelEnv unsets every variable useModelProxy reads or writes, and
// restores them after the test.
func clearModelEnv(t *testing.T) {
	t.Helper()
	for _, k := range append([]string{k8s.ModelProxyURLEnv, "OPENROUTER_API_KEY"}, modelProxyConflictEnv...) {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func tokenFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUseModelProxyOff(t *testing.T) {
	clearModelEnv(t)
	on, err := useModelProxy(&agent.Config{Agent: "claude"}, "/nonexistent")
	if on || err != nil {
		t.Fatalf("got %v, %v; want off", on, err)
	}
	if os.Getenv("ANTHROPIC_BASE_URL") != "" {
		t.Fatal("ANTHROPIC_BASE_URL set while the proxy is off")
	}
}

func TestUseModelProxySetsAgentEnv(t *testing.T) {
	clearModelEnv(t)
	t.Setenv(k8s.ModelProxyURLEnv, "http://agentloop-runstore.agentloop.svc:8091")
	on, err := useModelProxy(&agent.Config{Agent: "claude"}, tokenFile(t, "pod-tok\n"))
	if !on || err != nil {
		t.Fatalf("got %v, %v; want on", on, err)
	}
	if got := os.Getenv("ANTHROPIC_BASE_URL"); got != "http://agentloop-runstore.agentloop.svc:8091" {
		t.Fatalf("ANTHROPIC_BASE_URL = %q", got)
	}
	if got := os.Getenv("ANTHROPIC_AUTH_TOKEN"); got != "pod-tok" {
		t.Fatalf("ANTHROPIC_AUTH_TOKEN = %q", got)
	}
}

func TestUseModelProxyRefusesConflicts(t *testing.T) {
	for _, k := range modelProxyConflictEnv {
		t.Run("env "+k, func(t *testing.T) {
			clearModelEnv(t)
			t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
			t.Setenv(k, "sk-own")
			if _, err := useModelProxy(&agent.Config{Agent: "claude"}, tokenFile(t, "tok")); err == nil || !strings.Contains(err.Error(), k) {
				t.Fatalf("err = %v, want one naming %s", err, k)
			}
		})
		t.Run("acpx-config "+k, func(t *testing.T) {
			clearModelEnv(t)
			t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
			cfg := &agent.Config{Agent: "claude", Env: map[string]string{k: "x"}}
			if _, err := useModelProxy(cfg, tokenFile(t, "tok")); err == nil || !strings.Contains(err.Error(), k) {
				t.Fatalf("err = %v, want one naming %s", err, k)
			}
		})
	}
	t.Run("openrouter provider", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
		if _, err := useModelProxy(&agent.Config{Agent: "claude", Provider: "openrouter"}, tokenFile(t, "tok")); err == nil {
			t.Fatal("accepted an OpenRouter acpx-config")
		}
	})
	t.Run("empty token", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
		if _, err := useModelProxy(&agent.Config{Agent: "claude"}, tokenFile(t, " \n")); err == nil {
			t.Fatal("accepted an empty token file")
		}
	})
}
