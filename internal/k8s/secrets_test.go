package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// envFromNames returns the ordered secretRef names on container[0]'s envFrom,
// each tagged with whether it is optional, so tests can assert both the names
// and the optional flag in one pass.
func envFromNames(t *testing.T, spec PodSpec) []struct {
	name     string
	optional bool
} {
	t.Helper()
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		t.Fatalf("no containers in spec")
	}
	c0, _ := containers[0].(map[string]any)
	list, _ := c0["envFrom"].([]any)
	out := make([]struct {
		name     string
		optional bool
	}, 0, len(list))
	for _, e := range list {
		m, _ := e.(map[string]any)
		ref, _ := m["secretRef"].(map[string]any)
		name, _ := ref["name"].(string)
		opt, _ := ref["optional"].(bool)
		out = append(out, struct {
			name     string
			optional bool
		}{name, opt})
	}
	return out
}

func TestInjectSecretEnvFromThreeLevels(t *testing.T) {
	spec := PodSpec{
		"containers": []any{map[string]any{"name": "worker"}},
	}
	out := injectSecretEnvFrom(spec, "acme", 42)
	got := envFromNames(t, out)
	want := []string{
		"agentloop-worker-env",
		"agentloop-repo-acme-env",
		"agentloop-repo-acme-issue-42-env",
	}
	if len(got) != len(want) {
		t.Fatalf("envFrom = %v, want %d entries", got, len(want))
	}
	for i, w := range want {
		if got[i].name != w {
			t.Errorf("envFrom[%d].name = %q, want %q (order matters: instance→repo→issue)", i, got[i].name, w)
		}
		if !got[i].optional {
			t.Errorf("envFrom[%d] (%s) must be optional so an absent Secret is a no-op", i, got[i].name)
		}
	}
	// The "-files" family is mounted, never envFrom-ed: a file-shaped value must
	// not also leak as an env var (issue #1185).
	for _, e := range got {
		if strings.HasSuffix(e.name, "-files") || strings.HasSuffix(e.name, "-secrets") {
			t.Errorf("envFrom must not carry a -files or legacy -secrets Secret, got %q", e.name)
		}
	}
}

func TestInjectSecretEnvFromPreservesTemplateEnvFrom(t *testing.T) {
	spec := PodSpec{
		"containers": []any{map[string]any{
			"name":    "worker",
			"envFrom": []any{map[string]any{"secretRef": map[string]any{"name": "operator-secret"}}},
		}},
	}
	out := injectSecretEnvFrom(spec, "acme", 7)
	got := envFromNames(t, out)
	if len(got) != 4 || got[0].name != "operator-secret" {
		t.Fatalf("template envFrom must be kept first, got %v", got)
	}
	// The convention Secrets are appended after the operator's, so on a key
	// collision the more-specific convention Secret wins.
	if got[3].name != "agentloop-repo-acme-issue-7-env" {
		t.Errorf("issue Secret should be last (most specific wins), got %v", got)
	}
}

func TestInjectSecretEnvFromSanitisesLoopName(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretEnvFrom(spec, "My Repo/Name", 3)
	got := envFromNames(t, out)
	want := "agentloop-repo-my-repo-name-env"
	if len(got) < 2 || got[1].name != want {
		t.Errorf("repo Secret name = %v, want %q (dns1123-sanitised)", got, want)
	}
}

func TestInjectSecretEnvFromNoLoopName(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretEnvFrom(spec, "", 5)
	got := envFromNames(t, out)
	if len(got) != 1 || got[0].name != "agentloop-worker-env" {
		t.Errorf("nameless loop should get only the instance Secret, got %v", got)
	}
}

func TestInjectSecretEnvFromNoContainers(t *testing.T) {
	spec := PodSpec{"containers": []any{}}
	// Must not panic and must leave the spec untouched.
	out := injectSecretEnvFrom(spec, "acme", 1)
	if containers, _ := out["containers"].([]any); len(containers) != 0 {
		t.Errorf("empty containers should stay empty, got %v", out["containers"])
	}
}

// secVol is one secret volume mount on container[0], joined with the backing
// Secret's name and optional flag, so tests assert the mount path, the Secret,
// the optional (no-op-when-absent) flag and read-only in one pass.
type secVol struct {
	mountPath  string
	secretName string
	optional   bool
	readOnly   bool
}

// secretVolumeMounts returns container[0]'s secret-backed volume mounts (those
// whose volume has a "secret" source), joined to that volume by name.
func secretVolumeMounts(t *testing.T, spec PodSpec) []secVol {
	t.Helper()
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		t.Fatalf("no containers in spec")
	}
	c0, _ := containers[0].(map[string]any)

	type vinfo struct {
		secretName string
		optional   bool
	}
	byName := map[string]vinfo{}
	volumes, _ := spec["volumes"].([]any)
	for _, v := range volumes {
		m, _ := v.(map[string]any)
		sec, ok := m["secret"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		sn, _ := sec["secretName"].(string)
		opt, _ := sec["optional"].(bool)
		byName[name] = vinfo{sn, opt}
	}

	mounts, _ := c0["volumeMounts"].([]any)
	out := make([]secVol, 0, len(mounts))
	for _, mm := range mounts {
		m, _ := mm.(map[string]any)
		name, _ := m["name"].(string)
		vi, ok := byName[name]
		if !ok {
			continue // not a secret-backed mount (e.g. an emptyDir)
		}
		mp, _ := m["mountPath"].(string)
		ro, _ := m["readOnly"].(bool)
		out = append(out, secVol{mountPath: mp, secretName: vi.secretName, optional: vi.optional, readOnly: ro})
	}
	return out
}

func TestInjectSecretVolumeThreeLevels(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretVolume(spec, "acme", 42)
	got := secretVolumeMounts(t, out)
	want := []secVol{
		{"/run/agentloop/secrets/instance", "agentloop-worker-files", true, true},
		{"/run/agentloop/secrets/repo", "agentloop-repo-acme-files", true, true},
		{"/run/agentloop/secrets/issue", "agentloop-repo-acme-issue-42-files", true, true},
	}
	if len(got) != len(want) {
		t.Fatalf("secret volume mounts = %v, want %d (instance→repo→issue)", got, len(want))
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("mount[%d] = %+v, want %+v", i, got[i], w)
		}
	}
}

// TestInjectSecretVolumeMountsOnlyFilesFamily is the regression guard for the
// exact leak issue #1185 reports: injectSecretVolume must mount ONLY the
// "-files" Secrets, never the "-env" family and never the retired "-secrets"
// name. Mounting an env-shaped Secret as files (or vice-versa) is the ambiguity
// the env/file split removes.
func TestInjectSecretVolumeMountsOnlyFilesFamily(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretVolume(spec, "acme", 42)
	got := secretVolumeMounts(t, out)
	if len(got) == 0 {
		t.Fatalf("expected file-secret mounts, got none")
	}
	for _, m := range got {
		if !strings.HasSuffix(m.secretName, "-files") {
			t.Errorf("mounted Secret %q is not a -files Secret (must never mount -env or legacy -secrets)", m.secretName)
		}
	}
}

func TestInjectSecretVolumePreservesTemplateVolumes(t *testing.T) {
	spec := PodSpec{
		"containers": []any{map[string]any{
			"name":         "worker",
			"volumeMounts": []any{map[string]any{"name": "data", "mountPath": "/data"}},
		}},
		"volumes": []any{map[string]any{"name": "data", "emptyDir": map[string]any{}}},
	}
	out := injectSecretVolume(spec, "acme", 7)

	volumes, _ := out["volumes"].([]any)
	if len(volumes) != 4 {
		t.Fatalf("volumes = %d, want 4 (template data + 3 secret levels)", len(volumes))
	}
	c0, _ := out["containers"].([]any)[0].(map[string]any)
	mounts, _ := c0["volumeMounts"].([]any)
	if len(mounts) != 4 {
		t.Fatalf("volumeMounts = %d, want 4", len(mounts))
	}
	first, _ := mounts[0].(map[string]any)
	if first["name"] != "data" {
		t.Errorf("template mount must be kept first, got %v", mounts[0])
	}
}

func TestInjectSecretVolumeNoLoopName(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretVolume(spec, "", 5)
	got := secretVolumeMounts(t, out)
	if len(got) != 1 || got[0].secretName != "agentloop-worker-files" {
		t.Errorf("nameless loop should get only the instance Secret volume, got %v", got)
	}
}

func TestInjectSecretVolumeNoContainers(t *testing.T) {
	spec := PodSpec{"containers": []any{}}
	out := injectSecretVolume(spec, "acme", 1)
	if containers, _ := out["containers"].([]any); len(containers) != 0 {
		t.Errorf("empty containers should stay empty, got %v", out["containers"])
	}
	if _, ok := out["volumes"]; ok {
		t.Errorf("no volumes should be added when there is no container, got %v", out["volumes"])
	}
}

// legacySecretServer is a fake API server that reports the named Secrets as
// present (200) and every other Secret as absent (404). It fails the test if a
// request reads a Secret's data (a non-metadata Accept) or hits a non-Secret
// path, proving checkNoLegacySecrets is a metadata-only existence probe that
// never pulls secret values to the leader.
func legacySecretServer(t *testing.T, present map[string]bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agentloop/secrets/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadata") {
			t.Errorf("Secret existence check must ask for metadata only, got Accept=%q", r.Header.Get("Accept"))
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/agentloop/secrets/")
		if present[name] {
			// Metadata only — deliberately no "data" field, mirroring a real
			// PartialObjectMetadata response.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":       "PartialObjectMetadata",
				"apiVersion": "meta.k8s.io/v1",
				"metadata":   map[string]any{"name": name, "namespace": "agentloop"},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "code": 404, "reason": "NotFound"})
	})
	return httptest.NewServer(mux)
}

func TestCheckNoLegacySecretsAllAbsent(t *testing.T) {
	ts := legacySecretServer(t, map[string]bool{})
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	if err := checkNoLegacySecrets(context.Background(), c, "agentloop", "acme", 42); err != nil {
		t.Errorf("no legacy Secret present should be nil, got %v", err)
	}
}

func TestCheckNoLegacySecretsRejects(t *testing.T) {
	cases := []struct {
		name    string
		present string
	}{
		{"instance", "agentloop-worker-secrets"},
		{"repo", "agentloop-repo-acme-secrets"},
		{"issue", "agentloop-repo-acme-issue-42-secrets"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := legacySecretServer(t, map[string]bool{tc.present: true})
			defer ts.Close()
			c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

			err := checkNoLegacySecrets(context.Background(), c, "agentloop", "acme", 42)
			if err == nil {
				t.Fatalf("legacy Secret %q present should fail the dispatch", tc.present)
			}
			if !errors.Is(err, ErrLegacySecretName) {
				t.Errorf("error should wrap ErrLegacySecretName, got %v", err)
			}
			// The message must name the offending Secret and the -env/-files fix.
			msg := err.Error()
			if !strings.Contains(msg, tc.present) {
				t.Errorf("error should name the offending Secret %q, got %q", tc.present, msg)
			}
			if !strings.Contains(msg, "-env") || !strings.Contains(msg, "-files") {
				t.Errorf("error should tell the operator to rename to -env or -files, got %q", msg)
			}
		})
	}
}

func TestCheckNoLegacySecretsNoLoopName(t *testing.T) {
	// A nameless loop only has the instance level; present it and confirm it is
	// still detected.
	ts := legacySecretServer(t, map[string]bool{"agentloop-worker-secrets": true})
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	if err := checkNoLegacySecrets(context.Background(), c, "agentloop", "", 0); !errors.Is(err, ErrLegacySecretName) {
		t.Errorf("nameless-loop instance legacy Secret should be rejected, got %v", err)
	}
}

func TestPresentFileSecrets(t *testing.T) {
	// Only the per-repo -files Secret exists; the instance and per-issue levels
	// do not. presentFileSecrets must return exactly the one present.
	ts := legacySecretServer(t, map[string]bool{"agentloop-repo-sharedinbox-files": true})
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	got, err := presentFileSecrets(context.Background(), c, "agentloop", "sharedinbox", 42)
	if err != nil {
		t.Fatalf("presentFileSecrets: %v", err)
	}
	if len(got) != 1 || got[0] != "agentloop-repo-sharedinbox-files" {
		t.Fatalf("want [agentloop-repo-sharedinbox-files], got %v", got)
	}
}

func TestPresentFileSecretsNoneExist(t *testing.T) {
	ts := legacySecretServer(t, map[string]bool{})
	defer ts.Close()
	c := &Client{BaseURL: ts.URL, Token: "t", Namespace: "agentloop", HTTPClient: &http.Client{Timeout: 2 * time.Second}}

	got, err := presentFileSecrets(context.Background(), c, "agentloop", "sharedinbox", 42)
	if err != nil {
		t.Fatalf("presentFileSecrets: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("want none present, got %v", got)
	}
}
