package k8s

import (
	"context"

	"github.com/guettli/agentloop/internal/agent"
)

// overlayWorkerCommand is the plain worker overlay for one agent run, the
// shape the overlay tests in job_test.go and secrets_test.go were written
// against. Production code builds worker Pods via buildWorkerPodSpec.
func overlayWorkerCommand(base PodSpec, binary, workerImage, defaultImage, acpxConfigPath string, issue agent.Issue, spec agent.StartSpec, grpc *GRPCWorkerConfig) PodSpec {
	return overlayPlain(base, workerImage, defaultImage, workerRun(binary, acpxConfigPath, issue, spec, grpc))
}

// overlayDevcontainerWorker is the devcontainer worker overlay for one agent
// run, the test counterpart of overlayWorkerCommand.
func overlayDevcontainerWorker(ctx context.Context, base PodSpec, binary, envbuilderImage, fallbackImage, defaultImage, cacheRepo, acpxConfigPath string, issue agent.Issue, spec agent.StartSpec, grpc *GRPCWorkerConfig) PodSpec {
	img := devcontainerImages{Envbuilder: envbuilderImage, Fallback: fallbackImage, Default: defaultImage, CacheRepo: cacheRepo}
	return overlayDevcontainer(ctx, base, img, workerRun(binary, acpxConfigPath, issue, spec, grpc))
}
