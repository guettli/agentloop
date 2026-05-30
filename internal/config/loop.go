package config

import (
	"fmt"
	"path/filepath"
	"sort"
)

// Loop is one loops/REPO-NAME directory: its config.yaml plus every prompt.
type Loop struct {
	// Name is the directory name (REPO-NAME).
	Name string

	// Dir is the absolute path of the loop directory.
	Dir string

	// Config is the parsed config.yaml.
	Config *Config

	// Prompts are the parsed prompts/*.md, sorted by Name.
	Prompts []*Prompt
}

// LoadLoop loads and validates one loops/REPO-NAME directory: config.yaml and
// every prompts/*.md file.
func LoadLoop(dir string) (*Loop, error) {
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
	for _, p := range promptPaths {
		prompt, err := LoadPrompt(p)
		if err != nil {
			return nil, err
		}
		prompts = append(prompts, prompt)
	}

	loop := &Loop{
		Name:    filepath.Base(dir),
		Dir:     dir,
		Config:  cfg,
		Prompts: prompts,
	}
	if err := loop.validate(); err != nil {
		return nil, fmt.Errorf("invalid loop %s: %w", dir, err)
	}
	return loop, nil
}

func (l *Loop) validate() error {
	if len(l.Prompts) == 0 {
		return fmt.Errorf("no prompts found in %s/prompts", l.Dir)
	}

	// Every label managed by any prompt must be globally unique across the
	// loop. This enforces all README invariants at once: InputLabels are
	// unique, ProcessingLabel/OutputLabel never collide with another prompt's
	// InputLabel, and the reserved-suffix derivation cannot clash (e.g. a
	// prompt named "plan-done" colliding with "plan"'s OutputLabel).
	owner := map[string]string{} // label -> "prompt.kind"
	for _, p := range l.Prompts {
		labels := []struct{ kind, val string }{
			{"inputLabel", p.InputLabel},
			{"processingLabel", p.ProcessingLabel},
			{"outputLabel", p.OutputLabel},
		}
		for _, lbl := range labels {
			key := fmt.Sprintf("%s.%s", p.Name, lbl.kind)
			if prev, ok := owner[lbl.val]; ok {
				return fmt.Errorf("label %q is used by both %s and %s", lbl.val, prev, key)
			}
			owner[lbl.val] = key
		}
	}
	return nil
}
