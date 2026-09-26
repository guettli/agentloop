package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"os"
)

// DaemonContainerName is the container in the agentloop Deployment that runs the
// daemon. ResolveOwnImage prefers it by name so an operator adding a sidecar
// cannot silently change which image workers inherit.
const DaemonContainerName = "agentloop"

// selfPod is the minimal shape needed to read our own container image. Kept
// local rather than extending the shared Pod type: nothing else needs spec, and
// a narrower struct cannot accidentally change how Pod unmarshals elsewhere.
type selfPod struct {
	Spec struct {
		Containers []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"containers"`
	} `json:"spec"`
}

// ResolveOwnImage returns the image this daemon is itself running, by reading its
// own Pod. It exists so the worker Pod template does not have to repeat the
// agentloop image: the Deployment that pins the daemon becomes the single source,
// and workers inherit it (issue #476 / gitops#474).
//
// Why read the API rather than take it from config: the Downward API cannot
// expose a container's image, and an explicit --worker-image flag would just be
// another copy of the same string to keep in step -- and one no image-bumping
// tool recognises, since those only understand a manifest's `image:` field. The
// only ref that stays is the Deployment's own, which is what we want.
//
// Best-effort by contract: callers treat an error as "no default" and fall back
// to whatever the template specifies, so a missing `pods get` permission or an
// unusual Pod name degrades to today's behaviour instead of blocking dispatch.
func ResolveOwnImage(ctx context.Context, c *Client, namespace string) (string, error) {
	// POD_NAME is the Downward API wiring; in a Pod the hostname is the Pod name
	// anyway, so the fallback covers a Deployment that never set it.
	name := os.Getenv("POD_NAME")
	if name == "" {
		h, err := os.Hostname()
		if err != nil {
			return "", fmt.Errorf("k8s: resolve own image: no POD_NAME and hostname failed: %w", err)
		}
		name = h
	}

	var pod selfPod
	if err := c.Get(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", namespace, name), &pod); err != nil {
		return "", fmt.Errorf("k8s: resolve own image: get pod %s/%s: %w", namespace, name, err)
	}

	for _, ct := range pod.Spec.Containers {
		if ct.Name == DaemonContainerName && ct.Image != "" {
			slog.Info("resolved own container image from pod spec",
				"component", "selfimage", "image", ct.Image, "podName", name, "namespace", namespace)
			return ct.Image, nil
		}
	}
	// Fall back to the first container so a renamed daemon container still works.
	if len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Image != "" {
		slog.Info("resolved own container image from pod spec (fallback to first container)",
			"component", "selfimage", "image", pod.Spec.Containers[0].Image, "podName", name, "namespace", namespace)
		return pod.Spec.Containers[0].Image, nil
	}
	return "", fmt.Errorf("k8s: resolve own image: pod %s/%s has no container image", namespace, name)
}
