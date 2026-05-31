// Package config loads and validates loops/REPO-NAME/config.yaml.
package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// DefaultHeadBranch is used when config.yaml does not set headBranch.
const DefaultHeadBranch = "main"

// Config is the parsed loops/REPO-NAME/config.yaml.
type Config struct {
	// RepoURL is the repository URL, e.g. https://github.com/guettli/agentloop.
	RepoURL string `yaml:"repoURL"`

	// Usernames is the allowlist of issue authors. Only issues created by one
	// of these users are processed. Required and non-empty: otherwise anyone
	// could instruct agents by creating an issue.
	Usernames []string `yaml:"usernames"`

	// ExclusionLabels globally excludes issues carrying any of these labels,
	// for example "NeedSupervisor".
	ExclusionLabels []string `yaml:"exclusionLabels"`

	// HeadBranch is the branch clones are reset to. Defaults to "main".
	HeadBranch string `yaml:"headBranch"`
}

// Load reads and validates config.yaml at path. Parsing is strict: unknown
// fields are an error.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)

	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.HeadBranch == "" {
		c.HeadBranch = DefaultHeadBranch
	}
}

func (c *Config) validate() error {
	if c.RepoURL == "" {
		return fmt.Errorf("repoURL is required")
	}
	if len(c.Usernames) == 0 {
		return fmt.Errorf("usernames is required and must not be empty")
	}
	for i, u := range c.Usernames {
		if u == "" {
			return fmt.Errorf("usernames[%d] must not be empty", i)
		}
	}
	return nil
}
