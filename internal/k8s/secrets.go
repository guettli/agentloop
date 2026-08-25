package k8s

import "fmt"

// Convention-named Secrets the dispatcher hands to every worker container, one
// per injection level. Operators create these Secrets out-of-band
// (kubectl/GitOps); AgentLoop only references them by name, so no secret value
// ever touches the config DB or the leader process. Every reference is optional,
// so an absent Secret at any level is a plain no-op.
//
// The names are:
//
//	agentloop-worker-secrets                          instance-wide
//	agentloop-repo-<loop>-secrets                     per repo (loop)
//	agentloop-repo-<loop>-issue-<number>-secrets      per issue
//
// where <loop> is the loop name run through dns1123 so the reference is always a
// valid Secret name.
//
// Each Secret is injected two ways, so an operator picks per key how the worker
// consumes it:
//
//   - as env vars (injectSecretEnvFrom): every data key becomes an environment
//     variable on the worker verbatim, which the agent inherits (run-issue execs
//     acpx without resetting the environment).
//   - as files (injectSecretVolume): every data key becomes a file under
//     /run/agentloop/secrets/<level>/, for file-shaped credentials such as a
//     kubeconfig, a client cert or an SSH key.
const instanceSecretName = "agentloop-worker-secrets"

// secretMountBase is the read-only directory under which the convention Secrets
// are mounted as files, one subdirectory per level.
const secretMountBase = "/run/agentloop/secrets"

// secretLevel is one convention-Secret injection level: the Secret's name and
// the subdirectory (under secretMountBase) its files are mounted at.
type secretLevel struct {
	name string
	dir  string
}

// secretLevels returns the ordered (instance → repo → issue) convention Secret
// levels for a run. The repo and issue levels are only added when the loop name
// yields a non-empty dns1123 label, so a nameless loop still gets the instance
// level.
func secretLevels(loopName string, issueNumber int) []secretLevel {
	levels := []secretLevel{{name: instanceSecretName, dir: "instance"}}
	loop := dns1123(loopName)
	if loop == "" {
		return levels
	}
	levels = append(levels, secretLevel{name: "agentloop-repo-" + loop + "-secrets", dir: "repo"})
	if issueNumber > 0 {
		levels = append(levels, secretLevel{
			name: fmt.Sprintf("agentloop-repo-%s-issue-%d-secrets", loop, issueNumber),
			dir:  "issue",
		})
	}
	return levels
}

// secretNames returns just the ordered Secret names for a run (see secretLevels).
func secretNames(loopName string, issueNumber int) []string {
	levels := secretLevels(loopName, issueNumber)
	names := make([]string, len(levels))
	for i, level := range levels {
		names[i] = level.name
	}
	return names
}

// injectSecretEnvFrom appends the optional Secret envFrom refs to container[0]
// of the worker PodSpec, ordered instance → repo → issue.
//
// Kubernetes applies envFrom entries in order and lets a later entry override an
// earlier one on a duplicate key, so this ordering makes the most specific level
// win: an env var in the per-issue Secret beats the same var in the per-repo
// Secret, which beats the instance-wide one. Container env entries (issueEnv)
// are applied after all envFrom, so they still win over every level.
//
// The refs are appended after any envFrom the operator already put in the
// template, so a convention Secret also overrides a template-level envFrom on a
// collision — again "more specific wins".
func injectSecretEnvFrom(spec PodSpec, loopName string, issueNumber int) PodSpec {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return spec
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return spec
	}

	envFrom, _ := c0["envFrom"].([]any)
	for _, name := range secretNames(loopName, issueNumber) {
		envFrom = append(envFrom, secretRef(name))
	}
	c0["envFrom"] = envFrom

	containers[0] = c0
	spec["containers"] = containers
	return spec
}

// injectSecretVolume mounts the same convention Secrets as files on
// container[0] of the worker PodSpec, the file-shaped counterpart of
// injectSecretEnvFrom. Each level is mounted read-only at
// secretMountBase/<level>/ (instance, repo, issue), so a file key such as
// "kubeconfig" lands at a stable path regardless of the repo or issue. Every
// volume is optional, so an absent Secret at any level is a plain no-op.
//
// This lets an operator hand the worker file-shaped credentials (a kubeconfig, a
// client cert, an SSH key) through the same per-repo/per-issue Secret channel
// used for env vars, without editing the shared worker template. Separate
// per-level subdirectories (rather than one merged projected volume) keep the
// issue → repo → instance precedence explicit and avoid the duplicate-key mount
// failure a projected volume hits when two levels share a data key.
func injectSecretVolume(spec PodSpec, loopName string, issueNumber int) PodSpec {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return spec
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return spec
	}

	volumes, _ := spec["volumes"].([]any)
	mounts, _ := c0["volumeMounts"].([]any)
	for _, level := range secretLevels(loopName, issueNumber) {
		volName := "agentloop-secret-" + level.dir
		volumes = append(volumes, secretVolume(volName, level.name))
		mounts = append(mounts, map[string]any{
			"name":      volName,
			"mountPath": secretMountBase + "/" + level.dir,
			"readOnly":  true,
		})
	}
	spec["volumes"] = volumes
	c0["volumeMounts"] = mounts

	containers[0] = c0
	spec["containers"] = containers
	return spec
}

// secretRef builds an optional envFrom secretRef entry in PodSpec map form.
func secretRef(name string) map[string]any {
	return map[string]any{
		"secretRef": map[string]any{"name": name, "optional": true},
	}
}

// secretVolume builds an optional secret volume in PodSpec map form, the
// file-shaped counterpart of secretRef.
func secretVolume(volName, secretName string) map[string]any {
	return map[string]any{
		"name":   volName,
		"secret": map[string]any{"secretName": secretName, "optional": true},
	}
}
