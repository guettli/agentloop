package loop

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// recordingDispatcher wraps the detached-subprocess test dispatcher and records
// the resolved acpx-config each Start receives, captured synchronously in the
// leader before the child is spawned. It lets an end-to-end test assert which
// AI tool the loop routed an issue to, without racing the detached agent.
type recordingDispatcher struct {
	localTestDispatcher
	lastConfig *agent.Config
	lastIssue  agent.Issue
}

func (d *recordingDispatcher) Start(ctx context.Context, issue agent.Issue, spec agent.StartSpec) (lock.Info, error) {
	d.lastConfig = spec.Config
	d.lastIssue = issue
	return d.localTestDispatcher.Start(ctx, issue, spec)
}

// TestRunRoutesIssueToAITool is the end-to-end check for label-selected AI
// tools: a small issue carries both the loop input label (loop/plan) and a
// tool label (ai/openrouter). A full r.Run tick must pick it up and dispatch it
// with the tool's config — agent swapped to "codex", base --approve-all still
// inherited, and the tool list stripped from what the worker sees — rather than
// the repo's base "claude" config.
func TestRunRoutesIssueToAITool(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan", "ai/openrouter")

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	cfg, err := agent.ParseConfig([]byte(
		"agent: claude\nglobalArgs: [--approve-all]\n" +
			"tools:\n  - {name: openrouter, label: ai/openrouter, agent: codex}\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	r.Acpx = cfg
	d := &recordingDispatcher{}
	r.Dispatcher = d

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue did not start: labels = %v", got)
	}
	if d.lastConfig == nil {
		t.Fatal("dispatcher received no Start — the issue was never dispatched")
	}
	if d.lastConfig.Agent != "codex" {
		t.Errorf("routed agent = %q, want %q (the ai/openrouter tool)", d.lastConfig.Agent, "codex")
	}
	if len(d.lastConfig.Agents) != 1 || d.lastConfig.Agents[0] != "codex" {
		t.Errorf("fallback Agents not reset to [codex]: %+v", d.lastConfig.Agents)
	}
	if !contains(d.lastConfig.GlobalArgs, "--approve-all") {
		t.Errorf("base GlobalArgs not inherited by the tool run: %+v", d.lastConfig.GlobalArgs)
	}
	if len(d.lastConfig.Tools) != 0 {
		t.Errorf("resolved config leaked the tool list to the worker: %+v", d.lastConfig.Tools)
	}
}

// TestRunUsesBaseConfigWithoutToolLabel is the control: the same base config,
// but the issue carries no tool label, so the base "claude" config runs.
func TestRunUsesBaseConfigWithoutToolLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	cfg, err := agent.ParseConfig([]byte(
		"agent: claude\ntools:\n  - {name: openrouter, label: ai/openrouter, agent: codex}\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	r.Acpx = cfg
	d := &recordingDispatcher{}
	r.Dispatcher = d

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if d.lastConfig == nil {
		t.Fatal("dispatcher received no Start — the issue was never dispatched")
	}
	if d.lastConfig.Agent != "claude" {
		t.Errorf("routed agent = %q, want base %q", d.lastConfig.Agent, "claude")
	}
}
