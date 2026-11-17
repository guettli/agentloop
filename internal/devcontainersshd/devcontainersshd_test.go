package devcontainersshd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readSpec(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatalf("not plain JSON: %v\n%s", err, b)
	}
	return spec
}

func TestInjectKeepsSpecAndAddsFeature(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, ".devcontainer", "devcontainer.json")
	write(t, path, `{
  // comment
  "build": {"dockerfile": "Dockerfile"},
  "remoteUser": "ci",
  "features": {
    "ghcr.io/devcontainers/features/go:1": {"version": "1.25"}, // trailing
  },
}`)
	got, err := Inject(ws, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("changed %s, want %s", got, path)
	}
	spec := readSpec(t, path)
	if spec["remoteUser"] != "ci" {
		t.Errorf("remoteUser lost: %v", spec)
	}
	features := spec["features"].(map[string]any)
	if _, ok := features["ghcr.io/devcontainers/features/go:1"]; !ok {
		t.Errorf("existing feature lost: %v", features)
	}
	if _, ok := features[FeatureRef]; !ok {
		t.Errorf("feature not added: %v", features)
	}
	for _, name := range []string{"devcontainer-feature.json", "install.sh", "agentloop-sshd", "agentloop-sshd-prepare"} {
		fi, err := os.Stat(filepath.Join(ws, ".devcontainer", FeatureDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if name != "devcontainer-feature.json" && fi.Mode()&0o111 == 0 {
			t.Errorf("%s not executable: %v", name, fi.Mode())
		}
	}
}

func TestInjectFindsDevcontainerLikeEnvbuilder(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		opts  Options
		want  string
	}{
		{"default", []string{".devcontainer/devcontainer.json", "devcontainer.json"}, Options{}, ".devcontainer/devcontainer.json"},
		{"root", []string{"devcontainer.json"}, Options{}, "devcontainer.json"},
		{"subfolder", []string{".devcontainer/b/devcontainer.json", ".devcontainer/a/devcontainer.json"}, Options{}, ".devcontainer/a/devcontainer.json"},
		{"dir option", []string{"env/devcontainer.json", ".devcontainer/devcontainer.json"}, Options{DevcontainerDir: "env"}, "env/devcontainer.json"},
		{"path option", []string{".devcontainer/other.json"}, Options{DevcontainerJSONPath: "other.json"}, ".devcontainer/other.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			for _, f := range tc.files {
				write(t, filepath.Join(ws, f), `{"image": "debian"}`)
			}
			got, err := Inject(ws, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(ws, tc.want)
			if got != want {
				t.Fatalf("changed %s, want %s", got, want)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(want), FeatureDir, "install.sh")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInjectSkips(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		opts  Options
	}{
		"no devcontainer":     {nil, Options{}},
		"dockerfile path":     {map[string]string{".devcontainer/devcontainer.json": `{"image": "debian"}`}, Options{DockerfilePath: "Dockerfile"}},
		"json path missing":   {nil, Options{DevcontainerJSONPath: "nope.json"}},
		"unparseable":         {map[string]string{".devcontainer/devcontainer.json": `{"image": `}, Options{}},
		"null":                {map[string]string{".devcontainer/devcontainer.json": `null`}, Options{}},
		"features not object": {map[string]string{".devcontainer/devcontainer.json": `{"features": []}`}, Options{}},
		"feature dir in repo": {map[string]string{".devcontainer/devcontainer.json": `{"image": "debian"}`, ".devcontainer/" + FeatureDir + "/x": ""}, Options{}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			for f, content := range tc.files {
				write(t, filepath.Join(ws, f), content)
			}
			var before []byte
			if c, ok := tc.files[".devcontainer/devcontainer.json"]; ok {
				before = []byte(c)
			}
			_, err := Inject(ws, tc.opts)
			var skip *SkipError
			if !errors.As(err, &skip) {
				t.Fatalf("err = %v, want a *SkipError", err)
			}
			if before != nil {
				after, _ := os.ReadFile(filepath.Join(ws, ".devcontainer/devcontainer.json"))
				if string(after) != string(before) {
					t.Errorf("devcontainer.json changed on skip: %s", after)
				}
			}
		})
	}
}

func TestInjectAbsolutePathStringFeatureAndNumbers(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "env", "dc.json")
	write(t, path, `{"image": "debian", "features": {"ghcr.io/x/y:1": "latest"}, "big": 9007199254740993}`)
	if _, err := Inject(ws, Options{DevcontainerDir: filepath.Join(ws, "env"), DevcontainerJSONPath: path}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	for _, want := range []string{`"ghcr.io/x/y:1": "latest"`, `"big": 9007199254740993`, `"./agentloop-sshd": {`, `"contentHash": "` + Version() + `"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("devcontainer.json lacks %s:\n%s", want, b)
		}
	}
	if _, err := os.Stat(filepath.Join(ws, "env", FeatureDir, "agentloop-sshd-prepare")); err != nil {
		t.Fatal(err)
	}
}

func TestVersionIsStable(t *testing.T) {
	a, b := Version(), Version()
	if a != b || len(a) != 16 {
		t.Fatalf("Version() = %q, then %q", a, b)
	}
}

// TestFeatureDeclaresInjectedOptions: envbuilder fails the build on an
// option the feature does not declare.
func TestFeatureDeclaresInjectedOptions(t *testing.T) {
	b, err := feature.ReadFile("feature/devcontainer-feature.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Options map[string]any `json:"options"`
	}
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	if _, ok := spec.Options["contentHash"]; !ok {
		t.Errorf("devcontainer-feature.json does not declare contentHash: %s", b)
	}
}
