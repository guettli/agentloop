package k8s

import (
	"fmt"
	"maps"

	"github.com/guettli/agentloop/internal/runstore"
)

// The worker's RunStore credential is a projected ServiceAccount token for
// RunStoreAudience, bound to the worker Pod (issue #1540 step 1). The leader
// checks it with a TokenReview and allows only the worker's own run, so the
// Job spec no longer carries the shared RUNSTORE_TOKEN for anyone who can read
// Jobs.
//
// The token is not mounted into the worker container directly: a projected
// volume is always read-only, and envbuilder (devcontainer mode) rebuilds "/"
// and fails on read-only mounts (#1187, #1405). An init container copies it
// into a small in-memory emptyDir instead, the same for both modes. Since the
// copy is never refreshed, the token is requested for the Job's whole
// lifetime (runStoreTokenSecs).
const (
	runStoreTokenSourceVolume = "agentloop-runstore-token-src"
	runStoreTokenVolume       = "agentloop-runstore-token"
	runStoreTokenSourceDir    = "/var/run/secrets/agentloop-runstore"
	runStoreTokenDir          = "/run/agentloop/runstore"
	// RunStoreTokenFile is where the worker reads its token
	// (RUNSTORE_TOKEN_FILE).
	RunStoreTokenFile = runStoreTokenDir + "/token"
	// minTokenExpirationSecs is the shortest lifetime TokenRequest allows.
	minTokenExpirationSecs = 600
	// runStoreTokenMarginSecs covers the time between token issue and the
	// Job's deadline clock starting (image pull, init containers).
	runStoreTokenMarginSecs = 1800
)

// runStoreTokenSecs is the token lifetime for a Job with the given
// activeDeadlineSeconds: the deadline, the termination grace the wind-down
// save may still use, and a margin for Pod startup.
func runStoreTokenSecs(jobDeadlineSecs int64) int64 {
	secs := jobDeadlineSecs + workerTerminationGraceSecs + runStoreTokenMarginSecs
	return max(secs, minTokenExpirationSecs)
}

// injectRunStoreToken adds the token volumes, the copying init container and
// the worker container's mount. image runs the init container; it needs only
// sh and cp, which the agentloop image has.
func injectRunStoreToken(spec PodSpec, image string, expirationSecs int64) error {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return fmt.Errorf("k8s: pod spec has no containers for the RunStore token")
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return fmt.Errorf("k8s: pod spec container 0 is not an object")
	}
	volumes, _ := spec["volumes"].([]any)
	spec["volumes"] = append(volumes,
		map[string]any{
			"name": runStoreTokenSourceVolume,
			"projected": map[string]any{
				"sources": []any{map[string]any{
					"serviceAccountToken": map[string]any{
						"audience":          RunStoreAudience,
						"expirationSeconds": expirationSecs,
						"path":              "token",
					},
				}},
			},
		},
		map[string]any{
			"name":     runStoreTokenVolume,
			"emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "1Mi"},
		},
	)
	initContainers, _ := spec["initContainers"].([]any)
	// First, so every later init container can use the token: clone-repo
	// fetches its forge token from the leader with it (#1623).
	spec["initContainers"] = append([]any{map[string]any{
		"name":  "runstore-token",
		"image": image,
		// Readable by every user: the worker container may run as another
		// uid than this one, and nothing else shares the Pod.
		"command": []string{"sh", "-c", fmt.Sprintf("cp %s/token %s && chmod 0444 %s",
			runStoreTokenSourceDir, RunStoreTokenFile, RunStoreTokenFile)},
		"volumeMounts": []any{
			map[string]any{"name": runStoreTokenSourceVolume, "mountPath": runStoreTokenSourceDir, "readOnly": true},
			map[string]any{"name": runStoreTokenVolume, "mountPath": runStoreTokenDir},
		},
		"terminationMessagePolicy": "FallbackToLogsOnError",
		// It only copies one small file, so it needs little and may do
		// nothing else: this also keeps a namespace that requires limits or
		// enforces the restricted Pod Security profile from rejecting the Pod
		// because of a container agentloop added.
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "10m", "memory": "16Mi"},
			"limits":   map[string]any{"memory": "64Mi"},
		},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
	}}, initContainers...)
	mounts, _ := c0["volumeMounts"].([]any)
	c0["volumeMounts"] = append(mounts, map[string]any{"name": runStoreTokenVolume, "mountPath": runStoreTokenDir})
	containers[0] = c0
	spec["containers"] = containers
	shareLeaderForgeToken(spec, c0)
	return nil
}

// leaderTokenInits are the init containers that run agentloop's own git
// credential helper and so need the leader's forge token: agentloop's
// clone-repo and the Job template's doctor. Other init containers (the
// operator's, third-party images) do not get the RunStore token.
var leaderTokenInits = map[string]bool{"clone-repo": true, "doctor": true}

// shareLeaderForgeToken gives the leaderTokenInits what it needs to fetch its forge token from the leader
// when the worker does (#1623): the RunStore token mount and the env naming
// the endpoint, the token file and the mode. runstore-token runs first, so
// the token exists by then. Without that mode it changes nothing.
func shareLeaderForgeToken(spec PodSpec, worker map[string]any) {
	workerEnv, _ := worker["env"].([]any)
	var share []any
	fromLeader := false
	for _, e := range workerEnv {
		m, _ := e.(map[string]any)
		switch m["name"] {
		case runstore.ForgeTokenFromLeaderEnv:
			fromLeader = m["value"] == "1"
			share = append(share, maps.Clone(m))
		case runstore.EndpointEnv, runstore.TokenFileEnv:
			share = append(share, maps.Clone(m))
		}
	}
	if !fromLeader {
		return
	}
	inits, _ := spec["initContainers"].([]any)
	for i, raw := range inits {
		ic, _ := raw.(map[string]any)
		if ic == nil || !leaderTokenInits[fmt.Sprint(ic["name"])] {
			continue
		}
		env, _ := ic["env"].([]any)
		for _, e := range share {
			env = append(env, maps.Clone(e.(map[string]any)))
		}
		ic["env"] = env
		mounts, _ := ic["volumeMounts"].([]any)
		ic["volumeMounts"] = append(mounts, map[string]any{"name": runStoreTokenVolume, "mountPath": runStoreTokenDir, "readOnly": true})
		inits[i] = ic
	}
}
