package k8s

import (
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

// Only agentloop's clone-repo and the template's doctor get the RunStore
// token in leader mode; an operator's other init containers do not (#1623).
func TestShareLeaderForgeTokenOnlyToCredentialInits(t *testing.T) {
	worker := map[string]any{"name": "worker", "env": []any{
		envVar(runstore.EndpointEnv, "rs:9090"),
		envVar(runstore.TokenFileEnv, RunStoreTokenFile),
		envVar(runstore.ForgeTokenFromLeaderEnv, "1"),
	}}
	spec := PodSpec{
		"containers": []any{worker},
		"initContainers": []any{
			map[string]any{"name": "doctor"},
			map[string]any{"name": "clone-repo"},
			map[string]any{"name": "prep"},
		},
	}
	shareLeaderForgeToken(spec, worker)
	for _, raw := range spec["initContainers"].([]any) {
		ic := raw.(map[string]any)
		env, _ := ic["env"].([]any)
		mounts, _ := ic["volumeMounts"].([]any)
		want := ic["name"] != "prep"
		if got := len(env) == 3 && len(mounts) == 1; got != want {
			t.Errorf("%s: env %v mounts %v; want shared=%v", ic["name"], env, mounts, want)
		}
	}

	// Without leader mode nothing changes.
	worker["env"] = []any{envVar(runstore.EndpointEnv, "rs:9090")}
	spec["initContainers"] = []any{map[string]any{"name": "doctor"}}
	shareLeaderForgeToken(spec, worker)
	if _, ok := spec["initContainers"].([]any)[0].(map[string]any)["env"]; ok {
		t.Error("doctor got env without leader mode")
	}
}
