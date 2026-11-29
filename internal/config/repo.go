package config

import (
	"fmt"
	"log/slog"
	"sort"

	"github.com/guettli/agentloop/internal/agent"
)

// AcpxConfigFilename is the on-disk name of the per-repo acpx-config YAML the
// worker Pod reads from a shared volume. The daemon stages the DB-held YAML
// under this name so the worker's LoadConfig call sees the standard shape.
const AcpxConfigFilename = "acpx-config"

// DefaultAcpxConfigYAML is the acpx-config seeded for a repo created through
// the Web UI when the operator supplies no config of their own. Most repos
// share this minimal "run Claude, approve every tool call, on the pinned
// model" shape; it can be
// edited afterward on the repo's detail page. A repo must have a non-empty,
// parseable acpx-config or the tick engine rejects it (see scheduler.go), so
// the create path falls back to this rather than storing an empty string.
const DefaultAcpxConfigYAML = "agent: claude\nglobalArgs:\n  - --approve-all\n  - --model\n  - opus[1m]\n"

// Repo is one repository's full configuration as it lives in the config DB
// (or, for tests only, a temp directory the LoadRepo helper below reads).
type Repo struct {
	// Name is the repo identifier used in DB rows and URLs.
	Name string

	// Dir is the on-disk source path when the Repo was rehydrated via the
	// LoadRepo test helper. Empty for rows that come straight from the DB.
	Dir string

	// Config is the repo-level configuration.
	Config *Config

	// Prompts are the parsed prompts (user files plus any built-ins merged in),
	// sorted by Name.
	Prompts []*Prompt

	// Builtin records, by prompt Name, whether the prompt body came from the
	// embedded defaults (true) rather than a user file in prompts/ (false).
	Builtin map[string]bool

	// AcpxConfigYAML is the raw acpx-config YAML text loaded from
	// <Dir>/acpx-config (or persisted in the config DB). The daemon parses it
	// with internal/agent.ParseConfig before dispatching each run. Empty means
	// the file was absent at load time — a v2 daemon (issue #687) treats that
	// as an operator error since the config DB is the sole source of truth.
	AcpxConfigYAML string
}

// Validate reports whether r is a well-formed Repo. Exposed so alternate
// loaders (e.g. the internal/configdb SQLite store) can reuse the same
// cross-prompt invariants LoadRepo enforces.
func (r *Repo) Validate() error { return r.validate() }

func (r *Repo) validate() error {
	if len(r.Prompts) == 0 {
		return fmt.Errorf("no prompts found in %s/prompts", r.Dir)
	}

	// Every label managed by any prompt must be globally unique across the
	// repo. This enforces all README invariants at once: InputLabels are
	// unique, InProcessLabel/OutputLabel never collide with another prompt's
	// InputLabel, and the reserved-suffix derivation cannot clash (e.g. a
	// prompt named "plan-done" colliding with "plan"'s OutputLabel).
	owner := map[string]string{} // label -> "prompt.kind"
	for _, p := range r.Prompts {
		labels := []struct{ kind, val string }{
			{"inputLabel", p.InputLabel},
			{"inProcessLabel", p.InProcessLabel},
			{"outputLabel", p.OutputLabel},
		}
		if p.CIGateLabel != "" {
			labels = append(labels, struct{ kind, val string }{"ciGateLabel", p.CIGateLabel})
		}
		if p.QuestionsLabel != "" {
			labels = append(labels, struct{ kind, val string }{"questionsLabel", p.QuestionsLabel})
		}
		for _, lbl := range labels {
			key := fmt.Sprintf("%s.%s", p.Name, lbl.kind)
			if prev, ok := owner[lbl.val]; ok {
				return fmt.Errorf("label %q is used by both %s and %s", lbl.val, prev, key)
			}
			owner[lbl.val] = key
		}
	}

	// Build the sets of valid / forbidden route targets.
	type holding struct{ owner, kind string }
	validTargets := map[string]bool{SupervisorLabel: true, RouteClose: true}
	inputLabels := map[string]bool{}
	processing := map[string]holding{} // holding-state label -> {prompt, kind}
	for _, p := range r.Prompts {
		validTargets[p.InputLabel] = true
		validTargets[p.OutputLabel] = true
		for _, l := range p.ParkingLabels {
			validTargets[l] = true
		}
		inputLabels[p.InputLabel] = true
		processing[p.InProcessLabel] = holding{owner: p.Name, kind: "inProcessLabel"}
		if p.CIGateLabel != "" {
			processing[p.CIGateLabel] = holding{owner: p.Name, kind: "ciGateLabel"}
		}
	}
	for _, p := range r.Prompts {
		for token, target := range p.Routes {
			if h, isProc := processing[target]; isProc {
				return fmt.Errorf("prompt %s: routes[%q] target %q is %s's %s; routes must not target a processing state",
					p.Name, token, target, h.owner, h.kind)
			}
			if validTargets[target] {
				continue
			}
			// Unknown target. A loop/*-namespaced one is a typo'd state label
			// that would strand the issue on a label no poll acts on. A plain
			// one is a parking target that no prompt declared in its
			// parkingLabels — most dangerously a typo in the destructive
			// `close` route (`closed`, `Close`, `cls`), which would create a
			// junk label and park the issue instead of closing it. Both are
			// rejected. (validTargets already holds every prompt's input,
			// output and declared parking labels plus the reserved sentinels.)
			return fmt.Errorf("prompt %s: routes[%q] target %q is not a known input/output label, declared parkingLabels entry, or reserved sentinel (%q or %q) in this repo",
				p.Name, token, target, SupervisorLabel, RouteClose)
		}
		// ciPassLabel must name an InputLabel of some prompt in this repo:
		// moving to an OutputLabel would not re-trigger anything, and a
		// processing label would jam the issue without a live agent.
		if p.CIPassLabel != "" && !inputLabels[p.CIPassLabel] {
			return fmt.Errorf("prompt %s: ciPassLabel %q must name an inputLabel of some prompt in this repo",
				p.Name, p.CIPassLabel)
		}
	}
	if err := r.validatePromptTools(); err != nil {
		return err
	}
	r.warnSameAgentReview()
	return nil
}

// warnSameAgentReview logs a finding when a reviewsPR prompt would run on the
// same agent as the prompt that feeds it — i.e. when the reviewer is the model
// that wrote the code, which docs/features.md rules out: "a review that quietly
// ran on the model that wrote the code is worth less than no review".
//
// It is a warning, not a validation error, and both halves of that are
// deliberate:
//
//   - A warning, because the built-in review prompt (internal/config/defaults/
//     review.md) cannot declare a `tool:` — tool names are the operator's, not
//     ours — so every repo that adopts the built-in prompt without adding its
//     own tool lands in exactly this shape. Rejecting the config would take such
//     a fleet down on upgrade; the fix is a config edit the operator has to make
//     knowingly.
//   - Here rather than in internal/doctor (issue #1411 planned it there),
//     because a repo's prompts live in config-DB rows, not in a file the doctor
//     can be pointed at. This is the one place that holds both the prompts and
//     the acpx-config.
func (r *Repo) warnSameAgentReview() {
	var reviewers []*Prompt
	for _, p := range r.Prompts {
		if p.ReviewsPR {
			reviewers = append(reviewers, p)
		}
	}
	if len(reviewers) == 0 {
		return
	}
	cfg, err := agent.ParseConfig([]byte(r.AcpxConfigYAML))
	if err != nil {
		// An absent or unparseable acpx-config is reported by validatePromptTools
		// (when a prompt names a tool) and by the tick engine regardless. Staying
		// quiet here keeps one fault to one message.
		return
	}
	for _, p := range reviewers {
		reviewAgent, err := promptAgent(cfg, p)
		if err != nil {
			continue
		}
		for _, feeder := range FeedersOf(r.Prompts, p) {
			codeAgent, err := promptAgent(cfg, feeder)
			if err != nil || codeAgent != reviewAgent {
				continue
			}
			slog.Warn("review prompt runs on the same agent as the prompt it reviews; the review is worth little",
				"component", "config", "repo", r.Name, "reviewPrompt", p.Name, "codePrompt", feeder.Name,
				"agent", reviewAgent, "reviewTool", p.Tool, "codeTool", feeder.Tool,
				"remediation", "give the review prompt a tool: naming a different agent in this repo's acpx-config "+
					"(see docs/features.md: a review that ran on the model that wrote the code is worth less than no review)")
		}
	}
}

// promptAgent names the agent binary a run of p would use: its tool's agent when
// it declares a `tool:`, otherwise the acpx-config's base agent (which
// ParseConfig always defaults, so this is never empty on a parsed config).
func promptAgent(cfg *agent.Config, p *Prompt) (string, error) {
	if p.Tool == "" {
		return cfg.Agent, nil
	}
	resolved, err := cfg.ResolveTool(p.Tool)
	if err != nil {
		return "", err
	}
	return resolved.Agent, nil
}

// FeedersOf returns the prompts that hand work to p: one whose ciPassLabel moves
// an issue to p's input label (the review step's documented wiring — the code
// prompt waits for CI, then hands the green PR to the reviewer), or one that
// routes there directly. Self-references are skipped: a review prompt whose
// changes-requested route points at its own input would otherwise compare
// against itself.
func FeedersOf(prompts []*Prompt, p *Prompt) []*Prompt {
	var out []*Prompt
	for _, q := range prompts {
		if q == p {
			continue
		}
		if q.CIPassLabel == p.InputLabel {
			out = append(out, q)
			continue
		}
		for _, target := range q.Routes {
			if target == p.InputLabel {
				out = append(out, q)
				break
			}
		}
	}
	return out
}

// validatePromptTools checks every prompt's `tool:` against the tools declared
// in the repo's acpx-config, so a typo'd or stale tool name fails at config
// load instead of silently running the phase on the base agent — the exact
// failure the per-prompt override exists to prevent (a review that quietly
// runs on the same model that wrote the code).
//
// The acpx-config is parsed ONLY when at least one prompt sets `tool:`. An
// absent or unparseable acpx-config is a separate, later error (the tick
// engine rejects the repo — see scheduler.go), and legacy rows may carry an
// empty one; parsing unconditionally here would turn that into a config-load
// failure for repos that never asked for per-prompt tools.
func (r *Repo) validatePromptTools() error {
	var want []*Prompt
	for _, p := range r.Prompts {
		if p.Tool != "" {
			want = append(want, p)
		}
	}
	if len(want) == 0 {
		return nil
	}
	cfg, err := agent.ParseConfig([]byte(r.AcpxConfigYAML))
	if err != nil {
		return fmt.Errorf("prompt %s: tool %q needs a parseable acpx-config: %w", want[0].Name, want[0].Tool, err)
	}
	known := map[string]bool{}
	for _, t := range cfg.Tools {
		known[t.Name] = true
	}
	for _, p := range want {
		if !known[p.Tool] {
			return fmt.Errorf("prompt %s: tool %q is not declared in this repo's acpx-config tools: list (known: %v)",
				p.Name, p.Tool, sortedToolNames(known))
		}
	}
	return nil
}

// sortedToolNames renders the known tool names for an error message in a
// stable order, so the same misconfiguration always produces the same text.
func sortedToolNames(known map[string]bool) []string {
	out := make([]string, 0, len(known))
	for n := range known {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
