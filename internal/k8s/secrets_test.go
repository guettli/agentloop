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
