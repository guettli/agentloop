// Package devcontainersshd adds OpenSSH to prebuilt devcontainer images
// (saas plan #1516, step A4): IDE workspaces run sshd from the same image the
// agent workers run, so developer and agent share one environment.
//
// The prebuild Pod runs Inject (as `agentloop devcontainer-sshd`) between the
// repo clone and envbuilder. It writes the local devcontainer feature
// "agentloop-sshd" next to the repo's devcontainer.json and adds it to that
// file's features; envbuilder then builds it into the image like any other
// feature. The clone is the prebuild's own throwaway copy, so the repo itself
// is not touched. What the feature installs is in feature/install.sh; the
// workspace starts /usr/local/bin/agentloop-sshd (feature/agentloop-sshd).
package devcontainersshd

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/tailscale/hujson"
)

// Command is the agentloop subcommand that runs Inject:
// `agentloop devcontainer-sshd WORKSPACE`.
const Command = "devcontainer-sshd"

// FeatureDir is the feature's directory next to devcontainer.json, and
// FeatureRef its reference in the features map.
const (
	FeatureDir = "agentloop-sshd"
	FeatureRef = "./" + FeatureDir
)

// Launcher is the program the feature installs; a workspace runs it as its
// main process, as the workspace user.
const Launcher = "/usr/local/bin/agentloop-sshd"

// Prepare is the root step the feature installs; a workspace runs it as
// envbuilder's setup script, before Launcher. It makes the account changes
// sshd needs at start rather than at build time, because envbuilder installs
// features in name order and the repo's own features, which may still create
// the user, run after this one.
const Prepare = "/usr/local/libexec/agentloop-sshd-prepare"

// Port is the port the launcher's sshd listens on by default.
const Port = 2222

//go:embed feature
var feature embed.FS

// Version identifies the feature's content. It is part of the prebuild key,
// so a change to the feature rebuilds every image.
func Version() string {
	h := sha256.New()
	_ = fs.WalkDir(feature, "feature", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := feature.ReadFile(path)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(h, "%s %d\n", path, len(b))
		h.Write(b)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Options locate devcontainer.json as envbuilder does: DevcontainerDir,
// DevcontainerJSONPath and DockerfilePath are ENVBUILDER_DEVCONTAINER_DIR,
// ENVBUILDER_DEVCONTAINER_JSON_PATH and ENVBUILDER_DOCKERFILE_PATH, empty
// when unset.
type Options struct {
	DevcontainerDir      string
	DevcontainerJSONPath string
	DockerfilePath       string
}

// OptionsFromEnv reads Options from envbuilder's environment variables.
func OptionsFromEnv() Options {
	return Options{
		DevcontainerDir:      os.Getenv("ENVBUILDER_DEVCONTAINER_DIR"),
		DevcontainerJSONPath: os.Getenv("ENVBUILDER_DEVCONTAINER_JSON_PATH"),
		DockerfilePath:       os.Getenv("ENVBUILDER_DOCKERFILE_PATH"),
	}
}

// SkipError reports why Inject left the checkout alone. envbuilder carries on
// in each of these cases (it builds a Dockerfile directly, or falls back to
// its default image), so the prebuild should too, just without sshd.
type SkipError struct{ Reason string }

func (e *SkipError) Error() string { return "devcontainersshd: not adding sshd: " + e.Reason }

func skip(format string, args ...any) error { return &SkipError{Reason: fmt.Sprintf(format, args...)} }

// Inject adds the agentloop-sshd feature to the devcontainer of the checkout
// in workspace and returns the devcontainer.json it changed. The file is
// rewritten as plain JSON (comments and trailing commas are dropped), which
// envbuilder reads just as well. A *SkipError means there is no
// devcontainer.json to add it to that envbuilder would build; other errors
// are failures.
func Inject(workspace string, opts Options) (string, error) {
	if opts.DockerfilePath != "" {
		return "", skip("ENVBUILDER_DOCKERFILE_PATH is set, envbuilder does not read devcontainer.json")
	}
	jsonPath, dir, err := findDevcontainerJSON(workspace, opts)
	if err != nil {
		return "", skip("%v", err)
	}
	raw, err := os.ReadFile(jsonPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", skip("%s does not exist", jsonPath)
	}
	if err != nil {
		return "", fmt.Errorf("devcontainersshd: %w", err)
	}
	std, err := hujson.Standardize(raw)
	if err != nil {
		return "", skip("parse %s: %v", jsonPath, err)
	}
	var spec map[string]any
	dec := json.NewDecoder(bytes.NewReader(std))
	dec.UseNumber() // keep numbers as written
	if err := dec.Decode(&spec); err != nil {
		return "", skip("parse %s: %v", jsonPath, err)
	}
	if spec == nil {
		return "", skip("%s is not a JSON object", jsonPath)
	}
	features := map[string]any{}
	switch f := spec["features"].(type) {
	case nil:
	case map[string]any:
		features = f
	default:
		return "", skip("%s: features is not an object", jsonPath)
	}
	// The hash becomes part of envbuilder's RUN line for the feature, the
	// only thing kaniko's layer cache keys that step on: without it, a
	// changed feature would reuse the old install layer.
	features[FeatureRef] = map[string]any{"contentHash": Version()}
	spec["features"] = features

	target := filepath.Join(dir, FeatureDir)
	if _, err := os.Lstat(target); err == nil {
		return "", skip("%s already exists in the repo", target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("devcontainersshd: %w", err)
	}
	if err := writeFeature(target); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return "", fmt.Errorf("devcontainersshd: encode %s: %w", jsonPath, err)
	}
	if err := os.WriteFile(jsonPath, append(out, '\n'), 0o644); err != nil {
		return "", fmt.Errorf("devcontainersshd: %w", err)
	}
	return jsonPath, nil
}

func writeFeature(target string) error {
	if err := os.Mkdir(target, 0o755); err != nil {
		return fmt.Errorf("devcontainersshd: %w", err)
	}
	entries, err := feature.ReadDir("feature")
	if err != nil {
		return fmt.Errorf("devcontainersshd: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		b, err := feature.ReadFile("feature/" + name)
		if err != nil {
			return fmt.Errorf("devcontainersshd: %w", err)
		}
		mode := os.FileMode(0o644)
		if name != "devcontainer-feature.json" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(target, name), b, mode); err != nil {
			return fmt.Errorf("devcontainersshd: %w", err)
		}
	}
	return nil
}

// findDevcontainerJSON mirrors envbuilder 1.3.0's findDevcontainerJSON: it
// returns the devcontainer.json envbuilder will build and the directory
// relative feature references resolve against.
func findDevcontainerJSON(workspace string, opts Options) (string, string, error) {
	if opts.DevcontainerDir != "" || opts.DevcontainerJSONPath != "" {
		dir := opts.DevcontainerDir
		if dir == "" {
			dir = ".devcontainer"
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workspace, dir)
		}
		p := opts.DevcontainerJSONPath
		if p == "" {
			p = "devcontainer.json"
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return p, dir, nil
	}
	for _, p := range []string{
		filepath.Join(workspace, ".devcontainer", "devcontainer.json"),
		filepath.Join(workspace, "devcontainer.json"),
	} {
		if isFile(p) {
			return p, filepath.Dir(p), nil
		}
	}
	entries, err := os.ReadDir(filepath.Join(workspace, ".devcontainer"))
	if err != nil {
		return "", "", fmt.Errorf("devcontainersshd: no devcontainer.json in %s: %w", workspace, err)
	}
	for _, e := range entries { // os.ReadDir sorts by name, as billy does
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(workspace, ".devcontainer", e.Name(), "devcontainer.json")
		if isFile(p) {
			return p, filepath.Dir(p), nil
		}
	}
	return "", "", fmt.Errorf("devcontainersshd: no devcontainer.json in %s", workspace)
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}
