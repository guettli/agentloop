package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePrompt(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPromptExplicitLabels(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
---
Please plan issue {{number}}.
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Name != "plan" {
		t.Errorf("Name = %q", p.Name)
	}
	if p.InProcessLabel != "loop/plan-in-process" || p.OutputLabel != "loop/plan-done" {
		t.Errorf("labels = %q / %q", p.InProcessLabel, p.OutputLabel)
	}
	if !p.OpenOnly {
		t.Errorf("OpenOnly should default to true")
	}
	if p.Concurrency != DefaultConcurrency {
		t.Errorf("Concurrency = %d", p.Concurrency)
	}
	if p.Timeout != DefaultTimeout {
		t.Errorf("Timeout = %s, want %s", p.Timeout, DefaultTimeout)
	}
	if p.Body != "Please plan issue {{number}}." {
		t.Errorf("Body = %q", p.Body)
	}
}

func TestLoadPromptRequiresAllLabels(t *testing.T) {
	cases := map[string]string{
		"missing inProcessLabel": "---\ninputLabel: loop/plan\noutputLabel: loop/plan-done\n---\nb",
		"missing outputLabel":    "---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\n---\nb",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadPrompt(writePrompt(t, "x.md", content))
			if err == nil || !strings.Contains(err.Error(), "Label") {
				t.Fatalf("expected a required-label error, got: %v", err)
			}
		})
	}
}

func TestLoadPromptExplicitOverrides(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-running
outputLabel: loop/code-finished
openOnly: false
concurrency: 3
---
Write the code.
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.InProcessLabel != "loop/code-running" || p.OutputLabel != "loop/code-finished" {
		t.Errorf("overrides not applied: %+v", p)
	}
	if p.OpenOnly {
		t.Errorf("OpenOnly should be false")
	}
	if p.Concurrency != 3 {
		t.Errorf("Concurrency = %d", p.Concurrency)
	}
}

func TestLoadPromptUnknownFieldFails(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
bogus: 1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected unknown-field error, got: %v", err)
	}
}

func TestLoadPromptMissingInputLabel(t *testing.T) {
	path := writePrompt(t, "x.md", `---
openOnly: true
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "inputLabel") {
		t.Fatalf("expected inputLabel error, got: %v", err)
	}
}

func TestLoadPromptNamespaceEnforced(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: plan
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("expected namespace error, got: %v", err)
	}
}

func TestLoadPromptEmptyBodyFails(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "body") {
		t.Fatalf("expected empty-body error, got: %v", err)
	}
}

func TestLoadPromptNoFrontMatterFails(t *testing.T) {
	path := writePrompt(t, "x.md", "Just a body, no front-matter.\n")
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "front-matter") {
		t.Fatalf("expected front-matter error, got: %v", err)
	}
}

func TestLoadPromptUnclosedFrontMatterFails(t *testing.T) {
	path := writePrompt(t, "x.md", "---\ninputLabel: loop/x\nbody without close\n")
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "not closed") {
		t.Fatalf("expected unclosed error, got: %v", err)
	}
}

func TestLoadPromptExplicitTimeout(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
timeout: 45m
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Timeout != 45*time.Minute {
		t.Errorf("Timeout = %s, want 45m", p.Timeout)
	}
}

func TestLoadPromptBadTimeout(t *testing.T) {
	cases := map[string]string{
		"unparseable": `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
timeout: forever
---
body
`,
		"non-positive": `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
timeout: 0s
---
body
`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadPrompt(writePrompt(t, "x.md", content))
			if err == nil || !strings.Contains(err.Error(), "timeout") {
				t.Fatalf("expected a timeout error, got: %v", err)
			}
		})
	}
}

func TestLoadPromptRoutes(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
routes:
  code-ready: loop/code
  escalate: NeedSupervisor
---
plan body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Routes["code-ready"] != "loop/code" || p.Routes["escalate"] != "NeedSupervisor" {
		t.Errorf("Routes = %#v", p.Routes)
	}
}

// A plain (non-loop-namespace) route target is a valid free-form parking
// label: it takes the issue out of the loop/* state machine and is ensured on
// first run, exactly like autoMergeLabel. It MUST be declared in parkingLabels,
// so a typo in the destructive `close` route cannot silently create a junk
// label (TestLoadPromptRoutesUndeclaredPlainTargetFails). The built-in triage
// prompt uses this to route "valid but not now" issues to `later`. Cross-prompt
// existence of a loop/*-namespaced target is still enforced, but at repo scope
// (TestLoadRepoRouteToUnknownLabelFails), not here.
func TestLoadPromptRoutesPlainParkTarget(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
routes:
  backlog: later
  done: close
parkingLabels: [later]
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Routes["backlog"] != "later" {
		t.Errorf("Routes[backlog] = %q, want later", p.Routes["backlog"])
	}
	if p.Routes["done"] != RouteClose {
		t.Errorf("Routes[done] = %q, want %q (RouteClose sentinel)", p.Routes["done"], RouteClose)
	}
	if len(p.ParkingLabels) != 1 || p.ParkingLabels[0] != "later" {
		t.Errorf("ParkingLabels = %#v, want [later]", p.ParkingLabels)
	}
}

// A typo in the destructive `close` route (`closed` instead of `close`) is a
// plain target not declared in parkingLabels. Before, it was silently accepted
// as a free-form parking label — EnsureLabel would then create a junk label and
// park the issue instead of closing it. It must now be rejected at load time,
// with the offending target named.
func TestLoadPromptRoutesUndeclaredPlainTargetFails(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
routes:
  done: closed
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected an undeclared-target error mentioning %q, got: %v", "closed", err)
	}
}

// A parking label declared in the loop/* namespace is a misconfiguration: a
// parking target must take the issue OUT of the state machine.
func TestLoadPromptParkingLabelInNamespaceFails(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
routes:
  backlog: loop/parked
parkingLabels: [loop/parked]
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("expected a namespace error for a loop/* parkingLabel, got: %v", err)
	}
}

func TestLoadPromptRoutesEmptyTarget(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
routes:
  go: ""
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("expected empty-target error, got: %v", err)
	}
}

func TestLoadPromptDefaultMaxRestarts(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxRestarts != DefaultMaxRestarts {
		t.Errorf("MaxRestarts = %d, want %d", p.MaxRestarts, DefaultMaxRestarts)
	}
}

func TestLoadPromptExplicitMaxRestarts(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxRestarts: 0
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxRestarts != 0 {
		t.Errorf("MaxRestarts = %d, want 0", p.MaxRestarts)
	}
}

func TestLoadPromptBadMaxRestarts(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxRestarts: -1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxRestarts") {
		t.Fatalf("expected maxRestarts error, got: %v", err)
	}
}

func TestLoadPromptDefaultMaxInfraRetries(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxInfraRetries != DefaultMaxInfraRetries {
		t.Errorf("MaxInfraRetries = %d, want %d", p.MaxInfraRetries, DefaultMaxInfraRetries)
	}
}

func TestLoadPromptExplicitMaxInfraRetries(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxInfraRetries: 0
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxInfraRetries != 0 {
		t.Errorf("MaxInfraRetries = %d, want 0", p.MaxInfraRetries)
	}
}

func TestLoadPromptBadMaxInfraRetries(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxInfraRetries: -2
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxInfraRetries") {
		t.Fatalf("expected maxInfraRetries error, got: %v", err)
	}
}

func TestLoadPromptDefaultMaxTimeouts(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxTimeouts != DefaultMaxTimeouts {
		t.Errorf("MaxTimeouts = %d, want %d", p.MaxTimeouts, DefaultMaxTimeouts)
	}
}

func TestLoadPromptExplicitMaxTimeouts(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxTimeouts: 0
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxTimeouts != 0 {
		t.Errorf("MaxTimeouts = %d, want 0", p.MaxTimeouts)
	}
}

func TestLoadPromptBadMaxTimeouts(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxTimeouts: -1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxTimeouts") {
		t.Fatalf("expected maxTimeouts error, got: %v", err)
	}
}

func TestLoadPromptDefaultMaxOOMRetries(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxOOMRetries != DefaultMaxOOMRetries {
		t.Errorf("MaxOOMRetries = %d, want %d", p.MaxOOMRetries, DefaultMaxOOMRetries)
	}
}

func TestLoadPromptExplicitMaxOOMRetries(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxOOMRetries: 0
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MaxOOMRetries != 0 {
		t.Errorf("MaxOOMRetries = %d, want 0", p.MaxOOMRetries)
	}
}

func TestLoadPromptBadMaxOOMRetries(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
maxOOMRetries: -1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxOOMRetries") {
		t.Fatalf("expected maxOOMRetries error, got: %v", err)
	}
}

func TestLoadPromptCIGate(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
maxCIFixes: 2
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIGateLabel != "loop/code-ci-pending" {
		t.Errorf("CIGateLabel = %q", p.CIGateLabel)
	}
	if p.MaxCIFixes != 2 {
		t.Errorf("MaxCIFixes = %d", p.MaxCIFixes)
	}
}

func TestLoadPromptDefaultsWhenCIGateUnset(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIGateLabel != "" {
		t.Errorf("CIGateLabel should default to empty, got %q", p.CIGateLabel)
	}
	if p.MaxCIFixes != DefaultMaxCIFixes {
		t.Errorf("MaxCIFixes = %d, want %d", p.MaxCIFixes, DefaultMaxCIFixes)
	}
}

func TestLoadPromptPendingInfraTimeoutDefault(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.PendingInfraTimeout != DefaultPendingInfraTimeout {
		t.Errorf("PendingInfraTimeout = %s, want %s", p.PendingInfraTimeout, DefaultPendingInfraTimeout)
	}
}

func TestLoadPromptPendingInfraTimeoutExplicit(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
pendingInfraTimeout: 90s
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.PendingInfraTimeout != 90*time.Second {
		t.Errorf("PendingInfraTimeout = %s, want 90s", p.PendingInfraTimeout)
	}
}

func TestLoadPromptPendingInfraTimeoutDisabled(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
pendingInfraTimeout: 0s
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.PendingInfraTimeout != 0 {
		t.Errorf("PendingInfraTimeout = %s, want 0 (disabled)", p.PendingInfraTimeout)
	}
}

func TestLoadPromptPendingInfraTimeoutNegativeRejected(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
pendingInfraTimeout: -5s
---
body
`)
	if _, err := LoadPrompt(path); err == nil || !strings.Contains(err.Error(), "pendingInfraTimeout") {
		t.Fatalf("expected a negative-duration error naming pendingInfraTimeout, got %v", err)
	}
}

func TestLoadPromptCIPendingTimeoutDefault(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIPendingTimeout != DefaultCIPendingTimeout {
		t.Errorf("CIPendingTimeout = %s, want %s", p.CIPendingTimeout, DefaultCIPendingTimeout)
	}
}

func TestLoadPromptCIPendingTimeoutExplicit(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
ciPendingTimeout: 1h15m
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIPendingTimeout != 75*time.Minute {
		t.Errorf("CIPendingTimeout = %s, want 1h15m", p.CIPendingTimeout)
	}
}

func TestLoadPromptCIPendingTimeoutDisabled(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
ciPendingTimeout: 0s
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIPendingTimeout != 0 {
		t.Errorf("CIPendingTimeout = %s, want 0", p.CIPendingTimeout)
	}
}

func TestLoadPromptCIPendingTimeoutBadDuration(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
ciPendingTimeout: not-a-duration
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciPendingTimeout") {
		t.Fatalf("expected ciPendingTimeout parse error, got: %v", err)
	}
}

func TestLoadPromptCIPendingTimeoutNegative(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
ciPendingTimeout: -5m
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciPendingTimeout") {
		t.Fatalf("expected ciPendingTimeout >=0 error, got: %v", err)
	}
}

func TestLoadPromptCIPendingTimeoutRequiresCIGate(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
ciPendingTimeout: 10m
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciPendingTimeout") || !strings.Contains(err.Error(), "ciGateLabel") {
		t.Fatalf("expected ciPendingTimeout-requires-ciGateLabel error, got: %v", err)
	}
}

func TestLoadPromptBadCIGateNamespace(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
ciGateLabel: ci-pending
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciGateLabel") {
		t.Fatalf("expected ciGateLabel namespace error, got: %v", err)
	}
}

func TestLoadPromptCIGateCollidesWithOutput(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
ciGateLabel: loop/x-done
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciGateLabel") {
		t.Fatalf("expected ciGateLabel-collides error, got: %v", err)
	}
}

func TestLoadPromptCIPassLabel(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
ciGateLabel: loop/x-ci-pending
ciPassLabel: loop/x
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIPassLabel != "loop/x" {
		t.Errorf("CIPassLabel = %q, want loop/x", p.CIPassLabel)
	}
}

func TestLoadPromptCIPassLabelDefaultsEmpty(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.CIPassLabel != "" {
		t.Errorf("CIPassLabel should default to empty, got %q", p.CIPassLabel)
	}
}

func TestLoadPromptCIPassLabelRequiresCIGate(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
ciPassLabel: loop/x
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciPassLabel") || !strings.Contains(err.Error(), "ciGateLabel") {
		t.Fatalf("expected ciPassLabel-requires-ciGateLabel error, got: %v", err)
	}
}

func TestLoadPromptCIPassLabelNamespace(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
ciGateLabel: loop/x-ci-pending
ciPassLabel: bad
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "ciPassLabel") {
		t.Fatalf("expected ciPassLabel namespace error, got: %v", err)
	}
}

func TestLoadPromptBadMaxCIFixes(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
maxCIFixes: -1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxCIFixes") {
		t.Fatalf("expected maxCIFixes error, got: %v", err)
	}
}

func TestLoadPromptUpdateIssueBody(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
updateIssueBody: true
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if !p.UpdateIssueBody {
		t.Errorf("UpdateIssueBody = false, want true")
	}
}

func TestLoadPromptUpdateIssueBodyDefaultsFalse(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.UpdateIssueBody {
		t.Errorf("UpdateIssueBody should default to false")
	}
}

func TestLoadPromptAutoMergeFields(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
autoMergeLabel: ship-it
waitingForReviewLabel: needs-eyes
mergeMethod: merge
maxConflictFixes: 5
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.AutoMergeLabel != "ship-it" {
		t.Errorf("AutoMergeLabel = %q", p.AutoMergeLabel)
	}
	if p.WaitingForReviewLabel != "needs-eyes" {
		t.Errorf("WaitingForReviewLabel = %q", p.WaitingForReviewLabel)
	}
	if p.MergeMethod != "merge" {
		t.Errorf("MergeMethod = %q", p.MergeMethod)
	}
	if p.MaxConflictFixes != 5 {
		t.Errorf("MaxConflictFixes = %d", p.MaxConflictFixes)
	}
}

func TestLoadPromptAutoMergeDefaults(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.AutoMergeLabel != "" {
		t.Errorf("AutoMergeLabel should default to empty, got %q", p.AutoMergeLabel)
	}
	if p.WaitingForReviewLabel != "" {
		t.Errorf("WaitingForReviewLabel should default to empty, got %q", p.WaitingForReviewLabel)
	}
	if p.MergeMethod != DefaultMergeMethod {
		t.Errorf("MergeMethod = %q, want %q", p.MergeMethod, DefaultMergeMethod)
	}
	if p.MaxConflictFixes != DefaultMaxConflictFixes {
		t.Errorf("MaxConflictFixes = %d, want %d", p.MaxConflictFixes, DefaultMaxConflictFixes)
	}
}

func TestLoadPromptWaitingForReviewDefaultsWhenAutoMergeSet(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
inProcessLabel: loop/code-in-process
outputLabel: loop/code-done
ciGateLabel: loop/code-ci-pending
autoMergeLabel: automerge
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.AutoMergeLabel != "automerge" {
		t.Errorf("AutoMergeLabel = %q, want %q", p.AutoMergeLabel, "automerge")
	}
	if p.WaitingForReviewLabel != DefaultWaitingForReviewLabel {
		t.Errorf("WaitingForReviewLabel = %q, want %q (the built-in default)",
			p.WaitingForReviewLabel, DefaultWaitingForReviewLabel)
	}
}

func TestLoadPromptAutoMergeNamespaceRejected(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
autoMergeLabel: loop/automerge
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "autoMergeLabel") {
		t.Fatalf("expected autoMergeLabel namespace error, got: %v", err)
	}
}

func TestLoadPromptWaitingForReviewRequiresAutoMerge(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
waitingForReviewLabel: needs-eyes
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "waitingForReviewLabel") || !strings.Contains(err.Error(), "autoMergeLabel") {
		t.Fatalf("expected waitingForReviewLabel-requires-autoMergeLabel error, got: %v", err)
	}
}

func TestLoadPromptBadMergeMethod(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
mergeMethod: cherry-pick
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "mergeMethod") {
		t.Fatalf("expected mergeMethod error, got: %v", err)
	}
}

func TestLoadPromptBadMaxConflictFixes(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
maxConflictFixes: -1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxConflictFixes") {
		t.Fatalf("expected maxConflictFixes error, got: %v", err)
	}
}

func TestLoadPromptBadConcurrency(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
concurrency: 0
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("expected concurrency error, got: %v", err)
	}
}

func TestLoadPromptMergeFixConcurrencyOverride(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
mergeFixConcurrency: 2
maxUnknownMergeabilityPolls: 7
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MergeFixConcurrency != 2 {
		t.Errorf("MergeFixConcurrency = %d, want 2", p.MergeFixConcurrency)
	}
	if p.MaxUnknownMergeabilityPolls != 7 {
		t.Errorf("MaxUnknownMergeabilityPolls = %d, want 7", p.MaxUnknownMergeabilityPolls)
	}
}

func TestLoadPromptMergeFixConcurrencyDefault(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.MergeFixConcurrency != DefaultMergeFixConcurrency {
		t.Errorf("MergeFixConcurrency = %d, want %d", p.MergeFixConcurrency, DefaultMergeFixConcurrency)
	}
	if p.MaxUnknownMergeabilityPolls != DefaultMaxUnknownMergeabilityPolls {
		t.Errorf("MaxUnknownMergeabilityPolls = %d, want %d", p.MaxUnknownMergeabilityPolls, DefaultMaxUnknownMergeabilityPolls)
	}
}

func TestLoadPromptBadMergeFixConcurrency(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
mergeFixConcurrency: 0
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "mergeFixConcurrency") {
		t.Fatalf("expected mergeFixConcurrency error, got: %v", err)
	}
}

func TestLoadPromptQuestionsLabelDefaultsEmpty(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.QuestionsLabel != "" {
		t.Errorf("QuestionsLabel should default to empty, got %q", p.QuestionsLabel)
	}
}

func TestLoadPromptQuestionsLabel(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
questionsLabel: loop/plan-questions
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.QuestionsLabel != "loop/plan-questions" {
		t.Errorf("QuestionsLabel = %q, want loop/plan-questions", p.QuestionsLabel)
	}
}

func TestLoadPromptQuestionsLabelNamespace(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
questionsLabel: plan-questions
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "questionsLabel") || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("expected questionsLabel namespace error, got: %v", err)
	}
}

func TestLoadPromptQuestionsLabelCollidesWithOutput(t *testing.T) {
	// questionsLabel must differ from outputLabel: the whole point of the
	// alternate label is to distinguish "ready to code" from "waiting for
	// answers", so collapsing them defeats the purpose.
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
questionsLabel: loop/plan-done
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "questionsLabel") {
		t.Fatalf("expected questionsLabel collision error, got: %v", err)
	}
}

func TestLoadPromptQuestionsLabelCollidesWithInput(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
inProcessLabel: loop/plan-in-process
outputLabel: loop/plan-done
questionsLabel: loop/plan
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "questionsLabel") {
		t.Fatalf("expected questionsLabel collision error, got: %v", err)
	}
}

func TestLoadPromptBadMaxUnknownMergeabilityPolls(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
maxUnknownMergeabilityPolls: -1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "maxUnknownMergeabilityPolls") {
		t.Fatalf("expected maxUnknownMergeabilityPolls error, got: %v", err)
	}
}
