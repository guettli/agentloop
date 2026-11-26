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
		// Resolved the way the leader stages it: normalizeOpenRouter has
		// already put ANTHROPIC_BASE_URL into Env.
		cfg, err := agent.ParseConfig([]byte("agent: claude\nprovider: openrouter\n"))
		if err != nil {
			t.Fatal(err)
		}
		cfg = cfg.Resolve(nil)
		_, err = useModelProxy(cfg, tokenFile(t, "tok"))
		if err == nil || !strings.Contains(err.Error(), "OpenRouter") {
			t.Fatalf("err = %v, want the OpenRouter hint", err)
		}
	})
	t.Run("non-claude fallback", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
		cfg := &agent.Config{Agent: "claude", Agents: []string{"claude", "codex"}}
		if _, err := useModelProxy(cfg, tokenFile(t, "tok")); err == nil || !strings.Contains(err.Error(), "codex") {
			t.Fatalf("err = %v, want one naming codex", err)
		}
	})
	t.Run("tool agent is not this run's agent", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
		// The shape of a real loop config: claude, plus a gemini tool the
		// review prompt selects. A plan or code run uses claude only.
		cfg, err := agent.ParseConfig([]byte("agent: claude\ntools:\n  - name: gemini\n    label: ai/gemini\n    agent: gemini\n"))
		if err != nil {
			t.Fatal(err)
		}
		if on, err := useModelProxy(cfg, tokenFile(t, "tok")); !on || err != nil {
			t.Fatalf("got %v, %v; want the proxy on", on, err)
		}
		gem, err := cfg.ResolveTool("gemini")
		if err != nil {
			t.Fatal(err)
		}
		clearModelEnv(t)
		t.Setenv(k8s.ModelProxyURLEnv, "http://proxy:8091")
		if _, err := useModelProxy(gem, tokenFile(t, "tok")); err == nil || !strings.Contains(err.Error(), "gemini") {
			t.Fatalf("gemini tool run: err = %v, want one naming gemini", err)
		}
	})
	t.Run("relative url", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(k8s.ModelProxyURLEnv, "agentloop-runstore:8091")
		if _, err := useModelProxy(&agent.Config{Agent: "claude"}, tokenFile(t, "tok")); err == nil {
			t.Fatal("accepted a URL without scheme")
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
