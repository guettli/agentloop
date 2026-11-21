package k8s

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
)

func TestRunStoreTokenSecs(t *testing.T) {
	if got, want := runStoreTokenSecs(2160), 2160+workerTerminationGraceSecs+runStoreTokenMarginSecs; got != want {
		t.Errorf("runStoreTokenSecs(2160) = %d, want %d", got, want)
	}
	if got := runStoreTokenSecs(-5000); got != minTokenExpirationSecs {
		t.Errorf("runStoreTokenSecs(-5000) = %d, want the TokenRequest minimum %d", got, minTokenExpirationSecs)
	}
}

// TestWorkerRunStoreTokenMounts pins how the token reaches the worker in both
// modes: container 0 mounts only the writable in-memory copy, never the
// read-only projected volume (envbuilder fails on read-only mounts, #1405),
// and only the copying init container sees the projected token.
func TestWorkerRunStoreTokenMounts(t *testing.T) {
	for _, devcontainer := range []bool{false, true} {
		in := workerPodInput{
			podEnv: podEnv{
				Template:        workspaceTestTemplate(),
				LoopName:        "acme",
				AgentloopBinary: "/usr/local/bin/agentloop",
				Devcontainer:    devcontainer,
				DefaultImage:    "ghcr.io/guettli/agentloop:v1",
				EnvbuilderImage: DefaultEnvbuilderImage,
				GRPC:            workspaceTestGRPC,
			},
			Issue:             agent.Issue{Number: 42},
			Spec:              agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s", CloneDir: "/data/agentloop/acme/issues/42"},
			RunStoreTokenSecs: 4000,
		}
		spec, err := buildWorkerPodSpec(context.Background(), in)
		if err != nil {
			t.Fatalf("devcontainer=%v: %v", devcontainer, err)
		}
		var projected map[string]any
		for _, raw := range spec["volumes"].([]any) {
			if v := raw.(map[string]any); v["name"] == runStoreTokenSourceVolume {
				projected = v
			}
		}
		if projected == nil {
			t.Fatalf("devcontainer=%v: no projected token volume", devcontainer)
		}
		sat := projected["projected"].(map[string]any)["sources"].([]any)[0].(map[string]any)["serviceAccountToken"].(map[string]any)
		if sat["audience"] != RunStoreAudience || sat["expirationSeconds"] != int64(4000) {
			t.Errorf("devcontainer=%v: token source = %v", devcontainer, sat)
		}
		c0 := spec["containers"].([]any)[0].(map[string]any)
		var hasCopy bool
		for _, raw := range c0["volumeMounts"].([]any) {
			m := raw.(map[string]any)
			if m["name"] == runStoreTokenSourceVolume {
				t.Errorf("devcontainer=%v: container 0 mounts the read-only projected token", devcontainer)
			}
			if m["name"] == runStoreTokenVolume {
				hasCopy = true
				if m["readOnly"] == true {
					t.Errorf("devcontainer=%v: token copy mounted read-only", devcontainer)
				}
			}
		}
		if !hasCopy {
			t.Errorf("devcontainer=%v: container 0 does not mount the token copy", devcontainer)
		}
		if envValue(c0["env"], "RUNSTORE_TOKEN_FILE") != RunStoreTokenFile {
			t.Errorf("devcontainer=%v: RUNSTORE_TOKEN_FILE = %q", devcontainer, envValue(c0["env"], "RUNSTORE_TOKEN_FILE"))
		}
		var copier map[string]any
		for _, raw := range spec["initContainers"].([]any) {
			ic := raw.(map[string]any)
			if ic["name"] == "runstore-token" {
				copier = ic
			}
			if _, has := envNames(ic)["RUNSTORE_TOKEN"]; has {
				t.Errorf("devcontainer=%v: init container %v carries RUNSTORE_TOKEN", devcontainer, ic["name"])
			}
		}
		if copier == nil || copier["image"] != "ghcr.io/guettli/agentloop:v1" {
			t.Errorf("devcontainer=%v: copying init container = %v", devcontainer, copier)
		}
	}
}

// TestPlainWorkerWithoutGRPCHasNoToken: a worker on the shared volume (fs
// backend) never calls the RunStore and gets no token.
func TestPlainWorkerWithoutGRPCHasNoToken(t *testing.T) {
	spec, err := buildWorkerPodSpec(context.Background(), workerPodInput{
		podEnv: podEnv{Template: workspaceTestTemplate(), LoopName: "acme", AgentloopBinary: "/usr/local/bin/agentloop"},
		Issue:  agent.Issue{Number: 42},
		Spec:   agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range spec["volumes"].([]any) {
		if raw.(map[string]any)["name"] == runStoreTokenSourceVolume {
			t.Fatal("fs-backend worker got a RunStore token")
		}
	}
}

// TestWorkerPodSpecRequiresTokenLifetime: a PV-free worker without a token
// lifetime is a programming error and fails instead of getting a default.
func TestWorkerPodSpecRequiresTokenLifetime(t *testing.T) {
	_, err := buildWorkerPodSpec(context.Background(), workerPodInput{
		podEnv: podEnv{Template: workspaceTestTemplate(), LoopName: "acme", AgentloopBinary: "/usr/local/bin/agentloop", GRPC: workspaceTestGRPC},
		Issue:  agent.Issue{Number: 42},
		Spec:   agent.StartSpec{Config: &agent.Config{Agent: "claude"}, Session: "s"},
	})
	if err == nil {
		t.Fatal("no error without RunStoreTokenSecs")
	}
}
