package k8s

import "fmt"

// Convention-named Secrets the dispatcher mounts (envFrom) on every worker
// container, one per injection level. Operators create these Secrets
// out-of-band (kubectl/GitOps); AgentLoop only references them by name, so no
// secret value ever touches the config DB or the leader process. All three
// refs are optional, so an absent Secret at any level is a plain no-op.
//
// The names are:
//
//	agentloop-worker-secrets                          instance-wide
//	agentloop-repo-<loop>-secrets                     per repo (loop)
//	agentloop-repo-<loop>-issue-<number>-secrets      per issue
//
// where <loop> is the loop name run through dns1123 so the reference is always
// a valid Secret name. Keys in the Secret's data become environment variables
// on the worker verbatim, which the agent inherits (run-issue execs acpx
// without resetting the environment).
const instanceSecretName = "agentloop-worker-secrets"

// injectSecretEnvFrom appends the three optional Secret envFrom refs to
// container[0] of the worker PodSpec, ordered instance → repo → issue.
//
// Kubernetes applies envFrom entries in order and lets a later entry override
// an earlier one on a duplicate key, so this ordering makes the most specific
// level win: an env var set in the per-issue Secret beats the same var in the
// per-repo Secret, which beats the instance-wide one. Container env entries
// (issueEnv) are applied after all envFrom, so they still win over every level.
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

// secretNames returns the ordered (instance → repo → issue) Secret names for a
// run. The repo and issue levels are only added when the loop name yields a
// non-empty dns1123 label, so a nameless loop still gets the instance level.
func secretNames(loopName string, issueNumber int) []string {
	names := []string{instanceSecretName}
	loop := dns1123(loopName)
	if loop == "" {
		return names
	}
	names = append(names, "agentloop-repo-"+loop+"-secrets")
	if issueNumber > 0 {
		names = append(names, fmt.Sprintf("agentloop-repo-%s-issue-%d-secrets", loop, issueNumber))
	}
	return names
}

// secretRef builds an optional envFrom secretRef entry in PodSpec map form.
func secretRef(name string) map[string]any {
	return map[string]any{
		"secretRef": map[string]any{"name": name, "optional": true},
	}
}
