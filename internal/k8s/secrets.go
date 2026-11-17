package k8s

import (
	"context"
	"errors"
	"fmt"
)

// Convention-named Secrets the dispatcher hands to every worker container, one
// per injection level. Operators create these Secrets out-of-band
// (kubectl/GitOps); AgentLoop only references them by name, so no secret value
// ever touches the config DB or the leader process. Every reference is optional,
// so an absent Secret at any level is a plain no-op.
//
// Each delivery path has its OWN Secret family, so a Secret can never leak the
// wrong way. The suffix picks the path:
//
//	agentloop-worker-<suffix>                          instance-wide
//	agentloop-repo-<loop>-<suffix>                     per repo (loop)
//	agentloop-repo-<loop>-issue-<number>-<suffix>      per issue
//
// where <loop> is the loop name run through dns1123 so the reference is always a
// valid Secret name.
//
// The two families are:
//
//   - "-env" (injectSecretEnvFrom): delivered via envFrom only. Every data key
//     becomes an environment variable on the worker verbatim, which the agent
//     inherits (run-issue execs acpx without resetting the environment). For
//     tokens, API keys, base URLs, paths.
//   - "-files" (injectSecretVolume): mounted read-only as files only. Every data
//     key becomes a file under /run/agentloop/secrets/<level>/, for file-shaped
//     credentials such as a kubeconfig, a client cert or an SSH key. Never enters
//     the environment, so a value redact.SecretEnvVars cannot scrub (a raw
//     kubeconfig) is never exposed as an env var.
//
// The legacy "-secrets" family injected the SAME Secret both ways, so a
// file-shaped value like a kubeconfig ALSO surfaced as an env var (e.g. "config")
// the fixed redact allowlist does not scrub (issue #1185). It is retired:
// checkNoLegacySecrets rejects a dispatch that still has one, telling the
// operator to rename it to "-env" (env delivery) or "-files" (file delivery).
const (
	envSuffix    = "env"
	fileSuffix   = "files"
	legacySuffix = "secrets"
)

// secretMountBase is the read-only directory under which the "-files" family is
// mounted, one subdirectory per level.
const secretMountBase = "/run/agentloop/secrets"

// ErrLegacySecretName is returned (wrapped) when a run still has one of the
// retired agentloop-*-secrets Secrets. The old name injected the Secret both as
// env vars and as files, which is the exact leak issue #1185 fixes, so the
// dispatch fails loudly rather than running with the ambiguous delivery.
var ErrLegacySecretName = errors.New("k8s: legacy agentloop-*-secrets Secret is no longer supported; rename it to -env (env-var delivery) or -files (file delivery)")

// secretLevel is one convention-Secret injection level: the Secret's name and
// the subdirectory (under secretMountBase) its files are mounted at.
type secretLevel struct {
	name string
	dir  string
}

// conventionLevels returns the ordered (instance → repo → issue) convention
// Secret levels for a run, named with the given suffix ("env", "files", or the
// legacy "secrets"). The repo and issue levels are only added when the loop name
// yields a non-empty dns1123 label, so a nameless loop still gets the instance
// level. Both families share this construction so their names cannot drift.
func conventionLevels(loopName string, issueNumber int, suffix string) []secretLevel {
	levels := []secretLevel{{name: "agentloop-worker-" + suffix, dir: "instance"}}
	loop := dns1123(loopName)
	if loop == "" {
		return levels
	}
	levels = append(levels, secretLevel{name: "agentloop-repo-" + loop + "-" + suffix, dir: "repo"})
	if issueNumber > 0 {
		levels = append(levels, secretLevel{
			name: fmt.Sprintf("agentloop-repo-%s-issue-%d-%s", loop, issueNumber, suffix),
			dir:  "issue",
		})
	}
	return levels
}

// workspaceSecretLevels are the Secrets an IDE workspace of the loop gets,
// separate from the worker levels on purpose: those hold agent credentials
// (model API keys, a loop's kubeconfig, mail passwords, …) that operators put
// there for agents, not for a developer shell. Instance and repo level only —
// a workspace belongs to no issue:
//
//	agentloop-workspace-<suffix>             every loop's workspaces
//	agentloop-workspace-repo-<loop>-<suffix> this loop's workspaces
//
// Every name starts with agentloop-workspace-, which no worker level does
// (they start with agentloop-worker- or agentloop-repo-), so no loop name can
// make a workspace level collide with a worker one.
func workspaceSecretLevels(loopName, suffix string) []secretLevel {
	levels := []secretLevel{{name: "agentloop-workspace-" + suffix, dir: "instance"}}
	loop := dns1123(loopName)
	if loop == "" {
		return levels
	}
	return append(levels, secretLevel{name: "agentloop-workspace-repo-" + loop + "-" + suffix, dir: "repo"})
}

// fileSecretLevels returns the "-files" family levels — mounted as files only.
func fileSecretLevels(loopName string, issueNumber int) []secretLevel {
	return conventionLevels(loopName, issueNumber, fileSuffix)
}

// legacySecretLevels returns the retired "-secrets" family levels, used only by
// checkNoLegacySecrets to detect and reject them.
func legacySecretLevels(loopName string, issueNumber int) []secretLevel {
	return conventionLevels(loopName, issueNumber, legacySuffix)
}

// injectSecretEnvFromLevels appends the optional "-env" Secret envFrom refs to
// container[0] of the worker PodSpec, ordered instance → repo → issue.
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
//
// levels selects the Secrets: the worker levels (conventionLevels) or a
// workspace's (workspaceSecretLevels).
func injectSecretEnvFromLevels(spec PodSpec, levels []secretLevel) PodSpec {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return spec
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return spec
	}

	envFrom, _ := c0["envFrom"].([]any)
	for _, level := range levels {
		envFrom = append(envFrom, secretRef(level.name))
	}
	c0["envFrom"] = envFrom

	containers[0] = c0
	spec["containers"] = containers
	return spec
}

// injectSecretVolumeLevels mounts the "-files" family Secrets as files on container[0]
// of the worker PodSpec, the file-shaped counterpart of injectSecretEnvFrom.
// Each level is mounted read-only at secretMountBase/<level>/ (instance, repo,
// issue), so a file key such as "kubeconfig" lands at a stable path regardless
// of the repo or issue. Every volume is optional, so an absent Secret at any
// level is a plain no-op.
//
// The "-files" family is NEVER envFrom-ed, so a file-shaped credential (a
// kubeconfig, a client cert) never also surfaces as an env var the fixed
// redact.SecretEnvVars allowlist cannot scrub (issue #1185).
//
// This lets an operator hand the worker file-shaped credentials through the same
// per-repo/per-issue Secret channel used for env vars, without editing the
// shared worker template. Separate per-level subdirectories (rather than one
// merged projected volume) keep the issue → repo → instance precedence explicit
// and avoid the duplicate-key mount failure a projected volume hits when two
// levels share a data key.
//
// levels selects the Secrets: the worker levels (conventionLevels) or a
// workspace's (workspaceSecretLevels).
func injectSecretVolumeLevels(spec PodSpec, levels []secretLevel) PodSpec {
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
	for _, level := range levels {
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

// checkNoLegacySecrets returns a non-nil error (wrapping ErrLegacySecretName)
// when any retired agentloop-*-secrets Secret still exists for a run. The old
// name injected the same Secret both as env vars and as files, which is the leak
// issue #1185 fixes, so a run that still has one must fail to dispatch with a
// rename instruction rather than silently run without its secrets.
//
// The check is metadata-only: it asks the API server whether the Secret exists,
// never reading its data, so no secret value touches the leader. Zero legacy
// Secrets returns nil.
func checkNoLegacySecrets(ctx context.Context, client *Client, namespace, loopName string, issueNumber int) error {
	var found []string
	for _, level := range legacySecretLevels(loopName, issueNumber) {
		exists, err := client.SecretExists(ctx, namespace, level.name)
		if err != nil {
			return fmt.Errorf("k8s: check for legacy Secret %q: %w", level.name, err)
		}
		if exists {
			found = append(found, level.name)
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("%w (found: %v)", ErrLegacySecretName, found)
}

// presentFileSecrets returns the names of the "-files" family Secrets that
// actually exist for a run. It is the metadata-only probe (like
// checkNoLegacySecrets) behind the devcontainer warning in Start: a "-files"
// Secret is silently dropped for a devcontainer worker (injectSecretVolume is
// skipped there — envbuilder can't temp-remount a read-only Secret volume), so
// the daemon warns when one exists rather than leaving the drop invisible
// (issue #1330). Zero present returns an empty slice.
func presentFileSecrets(ctx context.Context, client *Client, namespace, loopName string, issueNumber int) ([]string, error) {
	var found []string
	for _, level := range fileSecretLevels(loopName, issueNumber) {
		exists, err := client.SecretExists(ctx, namespace, level.name)
		if err != nil {
			return nil, fmt.Errorf("k8s: check for -files Secret %q: %w", level.name, err)
		}
		if exists {
			found = append(found, level.name)
		}
	}
	return found, nil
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
