package k8s

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// TraceparentEnv is the W3C trace-context header name, spelled as the
// environment variable the OpenTelemetry SDKs look for. Every OTel SDK — the Go
// one the worker's `agentloop run-issue` uses, and the one inside Dagger —
// reads TRACEPARENT on startup and continues that trace instead of beginning a
// fresh one.
const TraceparentEnv = "TRACEPARENT"

// injectTraceparent stamps the current span context onto container[0] of the
// worker PodSpec.
//
// This is the seam that makes an agent run one trace instead of two. A tick
// dispatches a Job; a worker Pod in a different process on a different node
// pulls the repo, runs the agent and writes its result. Without propagation
// those are two unrelated traces and the causal chain — the multi-minute,
// cross-Pod part that is actually hard to debug — is invisible. With it, the
// worker's spans hang under the tick's span and the whole run renders as one
// waterfall in the /ci viewer that already exists.
//
// A no-op when ctx carries no recording span (tracing disabled, or a tick that
// was not itself traced): the propagator simply injects nothing, and the worker
// starts its own root trace exactly as it does today.
func injectTraceparent(ctx context.Context, spec PodSpec) PodSpec {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)

	tp := carrier["traceparent"]
	if tp == "" {
		return spec
	}

	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return spec
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return spec
	}

	envs, _ := c0["env"].([]any)
	c0["env"] = append(envs, envVar(TraceparentEnv, tp))

	// tracestate is optional and usually absent; carry it when a vendor put
	// something there, since dropping it silently breaks their sampling.
	if ts := carrier["tracestate"]; ts != "" {
		envs, _ = c0["env"].([]any)
		c0["env"] = append(envs, envVar("TRACESTATE", ts))
	}

	containers[0] = c0
	spec["containers"] = containers
	return spec
}
