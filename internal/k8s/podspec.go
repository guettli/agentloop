package k8s

import (
	"context"
	"fmt"

	"github.com/guettli/agentloop/internal/agent"
)

// workerPodInput is everything that determines a worker Pod's spec. It is the
// single input of buildWorkerPodSpec, so the Pod a worker Job runs and (later)
// the Pod a developer's IDE workspace runs can be derived from the same
// description instead of two hand-maintained manifests (saas plan #1516,
// step A1). It holds values only; building the spec makes no API calls.
type workerPodInput struct {
	// Template is the operator's base PodSpec (Job-template ConfigMap).
	Template PodSpec
	// LoopName selects the per-repo Secrets the Pod gets.
	LoopName string
	// AgentloopBinary is argv[0] of the worker inside the image.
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
	// ACPXConfigPath is where the staged acpx-config is, as the worker sees it.
	ACPXConfigPath string
	// Issue and Spec are the run the Pod executes.
	Issue agent.Issue
	Spec  agent.StartSpec
	// GRPC, when non-nil, makes the Pod PV-free (RunStore over gRPC).
	GRPC *GRPCWorkerConfig
}

// podInput assembles the dispatcher's half of a workerPodInput; the caller
// supplies the per-run fields.
func (d *JobDispatcher) podInput(acpxConfigPath string, issue agent.Issue, spec agent.StartSpec) workerPodInput {
	return workerPodInput{
		Template:            d.Template,
		LoopName:            d.LoopName,
		AgentloopBinary:     d.AgentloopBinary,
		WorkerImage:         d.WorkerImage,
		DefaultImage:        d.DefaultImage,
		Devcontainer:        d.Devcontainer,
		EnvbuilderImage:     d.envbuilderImage(),
		EnvbuilderCacheRepo: d.envbuilderCacheRepo(),
		ACPXConfigPath:      acpxConfigPath,
		Issue:               issue,
		Spec:                spec,
		GRPC:                d.GRPC,
	}
}

// buildWorkerPodSpec returns the complete PodSpec of a worker Pod: the
// operator's template overlaid with the worker command (plain or
// devcontainer), the caller's trace context, the "-env" Secrets as envFrom,
// the "-files" Secrets as volumes (not in devcontainer mode) and, for a
// PV-free worker, the termination grace period its wind-down snapshot needs.
//
// The template is shared by every run of a loop and is never mutated: it is
// deep-copied first, and a template that cannot be copied fails the build
// instead of being written into. The build makes no API calls; its only side
// effects are reading the global OpenTelemetry propagator (traceparent) and
// the warnings stripReadOnlyMountsForDevcontainer logs in devcontainer mode.
func buildWorkerPodSpec(ctx context.Context, in workerPodInput) (PodSpec, error) {
	template, err := deepCopyPodSpec(in.Template)
	if err != nil {
		return nil, fmt.Errorf("k8s: copy worker pod template: %w", err)
	}
	podSpec := overlayWorker(ctx, template, in)
	// Hand the worker Pod the current trace so its spans hang under this tick's
	// rather than starting a trace of their own. See traceparent.go.
	podSpec = injectTraceparent(ctx, podSpec)
	// Hand the worker the optional instance/repo/issue "-env" Secrets as env
	// vars (envFrom) so operator-managed secrets reach the worker (and the
	// agent) without any secret value passing through the config DB or the
	// leader. Runs after the overlay, which preserves envFrom. See secrets.go.
	podSpec = injectSecretEnvFrom(podSpec, in.LoopName, in.Issue.Number)
	// Mount the separate "-files" Secrets as files under
	// /run/agentloop/secrets/<level>/ for file-shaped credentials (kubeconfig,
	// client cert, …). The "-files" family is never envFrom-ed, so such a value
	// never also surfaces as an env var the redact allowlist cannot scrub
	// (issue #1185). NOT in devcontainer mode: envbuilder rebuilds "/" and
	// temp-remounts every existing mount, which fails on read-only Secret
	// volumes ("temp remount: … permission denied"). Devcontainer workers still
	// get their "-env" Secrets above; JobDispatcher.Start warns when "-files"
	// Secrets exist that a devcontainer worker therefore does not get (#1330).
	if !in.Devcontainer {
		podSpec = injectSecretVolume(podSpec, in.LoopName, in.Issue.Number)
	}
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

// overlayWorker lays the worker command over the (already copied) template:
// coder/envbuilder in devcontainer mode, the agentloop binary otherwise.
func overlayWorker(ctx context.Context, template PodSpec, in workerPodInput) PodSpec {
	if in.Devcontainer {
		return overlayDevcontainerWorker(ctx, template, in.AgentloopBinary, in.EnvbuilderImage, in.WorkerImage, in.DefaultImage, in.EnvbuilderCacheRepo, in.ACPXConfigPath, in.Issue, in.Spec, in.GRPC)
	}
	return overlayWorkerCommand(template, in.AgentloopBinary, in.WorkerImage, in.DefaultImage, in.ACPXConfigPath, in.Issue, in.Spec, in.GRPC)
}
