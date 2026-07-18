package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// AcpxConfigFilename is the on-disk name of the per-repo acpx-config YAML file.
// Kept as a package constant so LoadRepo, the exporter and the daemon agree
// without importing internal/agent (which would create a cycle).
const AcpxConfigFilename = "acpx-config"

// Repo is one loops/REPO-NAME directory: its config.yaml plus every prompt.
type Repo struct {
	// Name is the directory name (REPO-NAME).
	Name string

	// Dir is the absolute path of the repo config directory.
	Dir string

	// Config is the parsed config.yaml.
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

// LoadRepo loads and validates one loops/REPO-NAME directory: config.yaml and
// every prompts/*.md file, merging in the built-in plan/code/merge prompts for
// any name the user did not override (unless Config.DefaultPrompts is false).
func LoadRepo(dir string) (*Repo, error) {
	cfg, err := Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		return nil, err
	}

	promptPaths, err := filepath.Glob(filepath.Join(dir, "prompts", "*.md"))
	if err != nil {
		return nil, err
	}
	sort.Strings(promptPaths)

	var prompts []*Prompt
	builtin := map[string]bool{}
	userNames := map[string]bool{}
	for _, p := range promptPaths {
		prompt, err := LoadPrompt(p)
		if err != nil {
			return nil, err
		}
		userNames[prompt.Name] = true
		prompts = append(prompts, prompt)
	}

	if cfg.DefaultPrompts {
		for _, name := range DefaultNames {
			if userNames[name] {
				continue
			}
			d, err := LoadDefaultPrompt(name)
			if err != nil {
				return nil, err
			}
			builtin[name] = true
			prompts = append(prompts, d)
		}
		sort.Slice(prompts, func(i, j int) bool { return prompts[i].Name < prompts[j].Name })
	}

	repo := &Repo{
		Name:    filepath.Base(dir),
		Dir:     dir,
		Config:  cfg,
		Prompts: prompts,
		Builtin: builtin,
	}
	// acpx-config lives next to config.yaml. It is optional on disk (an
	// operator scaffolding a fresh loop directory writes it later) but the
	// v2 daemon requires it in the DB before dispatching a run. The loader
	// returns the raw bytes so the configdb round-trip persists and
	// rehydrates it verbatim (issue #687).
	acpxBytes, err := os.ReadFile(filepath.Join(dir, AcpxConfigFilename))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(dir, AcpxConfigFilename), err)
	}
	repo.AcpxConfigYAML = string(acpxBytes)
	if err := repo.validate(); err != nil {
		return nil, fmt.Errorf("invalid repo %s: %w", dir, err)
	}
	return repo, nil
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
	validTargets := map[string]bool{SupervisorLabel: true}
	inputLabels := map[string]bool{}
	processing := map[string]holding{} // holding-state label -> {prompt, kind}
	for _, p := range r.Prompts {
		validTargets[p.InputLabel] = true
		validTargets[p.OutputLabel] = true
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
			if !validTargets[target] {
				return fmt.Errorf("prompt %s: routes[%q] target %q is not a known input/output label in this repo (and is not %q)",
					p.Name, token, target, SupervisorLabel)
			}
		}
		// ciPassLabel must name an InputLabel of some prompt in this repo:
		// moving to an OutputLabel would not re-trigger anything, and a
		// processing label would jam the issue without a live agent.
		if p.CIPassLabel != "" && !inputLabels[p.CIPassLabel] {
			return fmt.Errorf("prompt %s: ciPassLabel %q must name an inputLabel of some prompt in this repo",
				p.Name, p.CIPassLabel)
		}
	}
	return nil
}
