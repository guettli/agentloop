package k8s

import (
	"context"
	"fmt"

	"github.com/guettli/agentloop/internal/agent"
)

// podEnv is the environment a loop's Pods run in: everything that is the same
// for an agent working on an issue and for a developer's IDE workspace of the
// same repo. Worker Pods and workspace Pods are both built from one podEnv, so
// the two cannot drift apart (saas plan #1516, steps A1/A2). It holds values
// only; building a spec from it makes no API calls.
type podEnv struct {
	// Template is the operator's base PodSpec (Job-template ConfigMap).
	Template PodSpec
	// LoopName selects the per-repo Secrets the Pod gets.
	LoopName string
	// AgentloopBinary is the agentloop binary inside the image.
	AgentloopBinary string
	// WorkerImage overrides container[0].image (plain mode) or is the
	// envbuilder fallback image (devcontainer mode). Empty keeps the template's.
	WorkerImage string
	// DefaultImage fills containers that name no image (the daemon's own image).
	DefaultImage string
	// Devcontainer selects envbuilder-based devcontainer mode.
	Devcontainer bool
	// EnvbuilderImage and EnvbuilderCacheRepo are the resolved (non-empty)
	// envbuilder image and layer-cache repo used in devcontainer mode.
	EnvbuilderImage     string
	EnvbuilderCacheRepo string
	// GRPC, when non-nil, makes worker Pods PV-free (RunStore over gRPC) and
	// tells devcontainer Pods how to clone the repo.
	GRPC *GRPCWorkerConfig
}

// podEnv is the loop-wide environment of this dispatcher's Pods.
func (d *JobDispatcher) podEnv() podEnv {
	return podEnv{
		Template:            d.Template,
		LoopName:            d.LoopName,
		AgentloopBinary:     d.AgentloopBinary,
		WorkerImage:         d.WorkerImage,
		DefaultImage:        d.DefaultImage,
		Devcontainer:        d.Devcontainer,
		EnvbuilderImage:     d.envbuilderImage(),
		EnvbuilderCacheRepo: d.envbuilderCacheRepo(),
		GRPC:                d.GRPC,
	}
}

// podRun is what one Pod's main process does inside a podEnv: the part that
// differs between an agent's run on an issue and an IDE workspace.
type podRun struct {
	// Argv is the main process of container[0].
	Argv []string
	// Env is appended to container[0]'s env (per-issue vars, RunStore access).
	Env []any
	// Issue selects the issue-level Secrets and labels log lines. The zero
	// Issue (a workspace) gets only the instance- and repo-level Secrets.
	Issue agent.Issue
	// Spec carries the paths: CloneDir (devcontainer workspace folder, prep
	// dir) and the prompt/output dirs the prep-data init creates.
	Spec agent.StartSpec
	// Clone, when non-nil, clones the repo into Spec.CloneDir in an init
	// container (devcontainer mode: envbuilder needs the repo to build).
	Clone *GRPCWorkerConfig
	// CloneEnv is the clone init container's env. A worker's carries the
	// RunStore endpoint and token its credential helper needs.
	CloneEnv []any
}

// workerRun is an agent run on an issue: `agentloop run-issue …` with the
// issue's env and, for a PV-free worker, the RunStore endpoint and token.
func workerRun(binary, acpxConfigPath string, issue agent.Issue, spec agent.StartSpec, grpc *GRPCWorkerConfig) podRun {
	env := issueEnv(issue)
	var cloneEnv []any
	if grpc != nil {
		env = append(env, runstoreEnv(grpc)...)
		cloneEnv = runstoreEnv(grpc)
	}
	return podRun{
		Argv:     append([]string{binary}, runIssueArgs(issue, spec, acpxConfigPath, grpc)...),
		Env:      env,
		Issue:    issue,
		Spec:     spec,
		Clone:    grpc,
		CloneEnv: cloneEnv,
	}
}

// workspaceCloneDir is where a workspace Pod's repo checkout lives, on the
// Pod's own /data volume.
const workspaceCloneDir = "/data/workspace"

// workspaceArgv keeps a workspace Pod's main container alive for a developer
// to attach to. Its own sshd replaces it in step A4 of #1516.
func workspaceArgv() []string { return []string{"sleep", "infinity"} }

// workspaceRun is an IDE workspace of the loop's repo. It is the worker Pod
// minus everything that belongs to one agent run: no run-issue command, no
// issue env or issue-level Secrets, and no RunStore endpoint or token, neither
// on the main container a developer has a shell in nor on the clone init
// container (whose env would be stored verbatim in the long-lived template).
// In devcontainer mode it keeps the clone init container, since envbuilder
// builds the environment from the repo; without a token the credential helper
// cannot authenticate, so that clone works for public repos only.
func workspaceRun(env podEnv) podRun {
	return podRun{
		Argv:  workspaceArgv(),
		Spec:  agent.StartSpec{CloneDir: workspaceCloneDir},
		Clone: env.GRPC,
	}
}

// workspaceEnv derives a workspace's podEnv from the loop's: the same
// environment, minus what lets a developer shell reach the fleet's
// credentials or tamper with what agents run.
//
//   - The template's own Secret references on containers[0] (envFrom
//     secretRefs, env valueFrom.secretKeyRef) are dropped. In production that
//     is agentloop-secrets — forge tokens, the SOPS age key, the token
//     encryption key — which the agents need and a workspace must not see. The
//     workspace still gets the loop's "-env" Secrets (instance and repo level),
//     which buildPodSpec adds after this.
//   - hostPath volumes become emptyDirs of the same name: the mounts stay valid,
//     but a developer cannot write into a cache (GOCACHE, npm) that agents on
//     the same node build from.
//   - No envbuilder layer cache: its push credential would land on the
//     workspace's /data, and a pushed layer would reach every agent build.
func workspaceEnv(env podEnv) (podEnv, error) {
	template, err := deepCopyPodSpec(env.Template)
	if err != nil {
		return podEnv{}, fmt.Errorf("k8s: copy pod template: %w", err)
	}
	dropTemplateSecretsFromMainContainer(template)
	isolateHostPathVolumes(template)
	env.Template = template
	env.EnvbuilderCacheRepo = ""
	return env, nil
}

// dropTemplateSecretsFromMainContainer removes every Secret reference the
// template itself put on containers[0]: secretRef entries in envFrom and env
// vars read via valueFrom.secretKeyRef. Plain env values and ConfigMap refs
// stay.
func dropTemplateSecretsFromMainContainer(spec PodSpec) {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return
	}
	if envFrom, ok := c0["envFrom"].([]any); ok {
		var kept []any
		for _, raw := range envFrom {
			if ref, _ := raw.(map[string]any); ref != nil && ref["secretRef"] != nil {
				continue
			}
			kept = append(kept, raw)
		}
		c0["envFrom"] = kept
		if len(kept) == 0 {
			delete(c0, "envFrom")
		}
	}
	if envs, ok := c0["env"].([]any); ok {
		var kept []any
		for _, raw := range envs {
			e, _ := raw.(map[string]any)
			if from, _ := e["valueFrom"].(map[string]any); from != nil && from["secretKeyRef"] != nil {
				continue
			}
			kept = append(kept, raw)
		}
		c0["env"] = kept
	}
}

// isolateHostPathVolumes replaces each hostPath volume with an emptyDir of the
// same name, so every volumeMount still resolves but nothing is shared with
// the node.
func isolateHostPathVolumes(spec PodSpec) {
	volumes, _ := spec["volumes"].([]any)
	for i, raw := range volumes {
		v, _ := raw.(map[string]any)
		if v == nil || v["hostPath"] == nil {
			continue
		}
		volumes[i] = map[string]any{"name": v["name"], "emptyDir": map[string]any{}}
	}
}

// buildPodSpec builds the PodSpec of run inside env: the template overlaid
// with the main process (plain or devcontainer), the "-env" Secrets as envFrom
// and the "-files" Secrets as volumes (not in devcontainer mode).
//
// The template is shared by every Pod of a loop and is never mutated: it is
// deep-copied first, and a template that cannot be copied fails the build
// instead of being written into. The build makes no API calls; in devcontainer
// mode stripReadOnlyMountsForDevcontainer may log a warning.
func buildPodSpec(ctx context.Context, env podEnv, run podRun) (PodSpec, error) {
	template, err := deepCopyPodSpec(env.Template)
	if err != nil {
		return nil, fmt.Errorf("k8s: copy pod template: %w", err)
	}
	podSpec := overlayRun(ctx, template, env, run)
	// Hand the Pod the optional instance/repo(/issue) "-env" Secrets as env
	// vars (envFrom) so operator-managed secrets reach the worker (and the
	// agent) without any secret value passing through the config DB or the
	// leader. Runs after the overlay, which preserves envFrom. See secrets.go.
	podSpec = injectSecretEnvFrom(podSpec, env.LoopName, run.Issue.Number)
	// Mount the separate "-files" Secrets as files under
	// /run/agentloop/secrets/<level>/ for file-shaped credentials (kubeconfig,
	// client cert, …). The "-files" family is never envFrom-ed, so such a value
	// never also surfaces as an env var the redact allowlist cannot scrub
	// (issue #1185). NOT in devcontainer mode: envbuilder rebuilds "/" and
	// temp-remounts every existing mount, which fails on read-only Secret
	// volumes ("temp remount: … permission denied"). Devcontainer Pods still
	// get their "-env" Secrets above; JobDispatcher.Start warns when "-files"
	// Secrets exist that a devcontainer worker therefore does not get (#1330).
	if !env.Devcontainer {
		podSpec = injectSecretVolume(podSpec, env.LoopName, run.Issue.Number)
	}
	return podSpec, nil
}

// overlayRun lays run over the (already copied) template: coder/envbuilder
// in devcontainer mode, the plain main process otherwise.
func overlayRun(ctx context.Context, template PodSpec, env podEnv, run podRun) PodSpec {
	if env.Devcontainer {
		return overlayDevcontainer(ctx, template, env.EnvbuilderImage, env.WorkerImage, env.DefaultImage, env.EnvbuilderCacheRepo, run)
	}
	return overlayPlain(template, env.WorkerImage, env.DefaultImage, run)
}

// workerPodInput is everything that determines a worker Pod's spec: the loop's
// podEnv plus the one agent run.
type workerPodInput struct {
	podEnv
	// ACPXConfigPath is where the staged acpx-config is, as the worker sees it.
	ACPXConfigPath string
	// Issue and Spec are the run the Pod executes.
	Issue agent.Issue
	Spec  agent.StartSpec
}

// podInput assembles this dispatcher's workerPodInput for one run.
func (d *JobDispatcher) podInput(acpxConfigPath string, issue agent.Issue, spec agent.StartSpec) workerPodInput {
	return workerPodInput{podEnv: d.podEnv(), ACPXConfigPath: acpxConfigPath, Issue: issue, Spec: spec}
}

// buildWorkerPodSpec returns the complete PodSpec of a worker Pod: buildPodSpec
// for the agent run, plus the caller's trace context and, for a PV-free
// worker, the termination grace period its wind-down snapshot needs.
func buildWorkerPodSpec(ctx context.Context, in workerPodInput) (PodSpec, error) {
	podSpec, err := buildPodSpec(ctx, in.podEnv, workerRun(in.AgentloopBinary, in.ACPXConfigPath, in.Issue, in.Spec, in.GRPC))
	if err != nil {
		return nil, err
	}
	// Hand the worker Pod the current trace so its spans hang under this tick's
	// rather than starting a trace of their own. See traceparent.go.
	podSpec = injectTraceparent(ctx, podSpec)
	// A PV-free worker winds down at (budget - DefaultWindDown) to snapshot the
	// environment before the wall (issue #1200). Set
	// terminationGracePeriodSeconds so Kubernetes does not SIGKILL mid-pack —
	// the default 30s is eaten by acpx's own 25s shutdownGrace.
	// JobDispatcher.WatchdogGrace carries the matching term into the Job
	// deadline, so the hard wall lands strictly after the wind-down + grace.
	if in.GRPC != nil {
		podSpec["terminationGracePeriodSeconds"] = workerTerminationGraceSecs
	}
	return podSpec, nil
}

// buildWorkspacePodSpec returns the PodSpec of an IDE workspace for the loop's
// repo: buildPodSpec for workspaceRun in workspaceEnv. It carries no trace
// context (it goes into a long-lived SandboxTemplate, not a single run) and no
// worker termination grace. It mounts no ServiceAccount token, since the
// loop's ServiceAccount may read Secrets and create Jobs, and restarts its
// main container, since a workspace is long-lived.
func buildWorkspacePodSpec(ctx context.Context, env podEnv) (PodSpec, error) {
	wsEnv, err := workspaceEnv(env)
	if err != nil {
		return nil, err
	}
	podSpec, err := buildPodSpec(ctx, wsEnv, workspaceRun(wsEnv))
	if err != nil {
		return nil, err
	}
	podSpec["automountServiceAccountToken"] = false
	podSpec["restartPolicy"] = "Always"
	return podSpec, nil
}
