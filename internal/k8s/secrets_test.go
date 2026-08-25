package k8s

import "testing"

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
		"agentloop-worker-secrets",
		"agentloop-repo-acme-secrets",
		"agentloop-repo-acme-issue-42-secrets",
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
	if got[3].name != "agentloop-repo-acme-issue-7-secrets" {
		t.Errorf("issue Secret should be last (most specific wins), got %v", got)
	}
}

func TestInjectSecretEnvFromSanitisesLoopName(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretEnvFrom(spec, "My Repo/Name", 3)
	got := envFromNames(t, out)
	want := "agentloop-repo-my-repo-name-secrets"
	if len(got) < 2 || got[1].name != want {
		t.Errorf("repo Secret name = %v, want %q (dns1123-sanitised)", got, want)
	}
}

func TestInjectSecretEnvFromNoLoopName(t *testing.T) {
	spec := PodSpec{"containers": []any{map[string]any{"name": "worker"}}}
	out := injectSecretEnvFrom(spec, "", 5)
	got := envFromNames(t, out)
	if len(got) != 1 || got[0].name != "agentloop-worker-secrets" {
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
		{"/run/agentloop/secrets/instance", "agentloop-worker-secrets", true, true},
		{"/run/agentloop/secrets/repo", "agentloop-repo-acme-secrets", true, true},
		{"/run/agentloop/secrets/issue", "agentloop-repo-acme-issue-42-secrets", true, true},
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
	if len(got) != 1 || got[0].secretName != "agentloop-worker-secrets" {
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
