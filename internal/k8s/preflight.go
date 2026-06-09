package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Sentinel errors returned by CheckWorkerImagePullSecret. The (forthcoming)
// agentloop preflight subcommand uses errors.Is on these to format an
// actionable message around the precise failure mode.
var (
	// ErrMissingPullSecret means the worker image lives on a non-default
	// registry but neither the PodSpec template nor the worker ServiceAccount
	// references an imagePullSecret. The matching ImagePullBackOff is what the
	// issue #219 report saw on a private ghcr image.
	ErrMissingPullSecret = errors.New("k8s: worker image needs an imagePullSecret but none is configured")

	// ErrUnreadablePullSecret means an imagePullSecret was referenced but the
	// underlying Secret could not be read or has the wrong type (anything other
	// than kubernetes.io/dockerconfigjson or kubernetes.io/dockercfg).
	ErrUnreadablePullSecret = errors.New("k8s: imagePullSecret is missing or has the wrong type")

	// ErrPullSecretHostMismatch means the imagePullSecret was readable but its
	// dockerconfigjson has no auths entry for the registry host the worker image
	// is hosted on — e.g. a quay.io secret while the image is on ghcr.io.
	ErrPullSecretHostMismatch = errors.New("k8s: imagePullSecret does not cover the worker image's registry host")
)

// CheckWorkerImagePullSecret verifies that the worker image declared in spec
// can be pulled by the worker namespace's service account. It is exposed for
// the forthcoming `agentloop preflight` subcommand to call from outside the
// cluster — agentloop itself does not invoke it on the hot path.
//
// The check passes (returns nil) when either:
//
//   - the image lives on a public registry treated as "no auth needed"
//     (currently docker.io), OR
//   - at least one imagePullSecret reachable from the PodSpec template or the
//     worker ServiceAccount is a kubernetes.io/dockerconfigjson Secret whose
//     auths map covers the image's registry host.
//
// Otherwise it returns one of ErrMissingPullSecret, ErrUnreadablePullSecret or
// ErrPullSecretHostMismatch with a wrapping message that names the image and
// the secret(s) inspected.
func CheckWorkerImagePullSecret(ctx context.Context, c *Client, namespace string, spec PodSpec) error {
	image := workerImageFromSpec(spec)
	if image == "" {
		return nil
	}
	host := registryHostOf(image)
	if isPublicRegistry(host) {
		return nil
	}
	saName, _ := spec["serviceAccountName"].(string)
	if saName == "" {
		// Kubernetes mounts the "default" SA into every Pod whose spec omits
		// serviceAccountName, so that is where its imagePullSecrets (if any)
		// live.
		saName = "default"
	}
	refs, err := collectPullSecretRefs(ctx, c, namespace, spec, saName)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return fmt.Errorf("%w: image %q on %q has no pull secret on the PodSpec template or on ServiceAccount %q",
			ErrMissingPullSecret, image, host, saName)
	}
	var lastMismatch error
	for _, name := range refs {
		ok, err := secretCoversHost(ctx, c, namespace, name, host)
		if err != nil {
			return fmt.Errorf("%w: secret %q in namespace %q: %v",
				ErrUnreadablePullSecret, name, namespace, err)
		}
		if ok {
			return nil
		}
		lastMismatch = fmt.Errorf("%w: secret %q in namespace %q has no auths entry for %q",
			ErrPullSecretHostMismatch, name, namespace, host)
	}
	return lastMismatch
}

// workerImageFromSpec extracts container[0].image from a worker PodSpec map.
// An empty result means the template has no first container or no image
// field, which the caller treats as "nothing to check".
func workerImageFromSpec(spec PodSpec) string {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return ""
	}
	c0, _ := containers[0].(map[string]any)
	image, _ := c0["image"].(string)
	return image
}

// registryHostOf returns the registry host portion of an image reference. It
// follows the same rule Kubernetes' image puller does: an image reference is
// "host/repo[:tag][@digest]" when the first slash-separated segment contains a
// "." or ":" or equals "localhost"; otherwise the host defaults to docker.io.
func registryHostOf(image string) string {
	// Strip @digest first — only the host segment matters here.
	if i := strings.Index(image, "@"); i != -1 {
		image = image[:i]
	}
	first, _, hasSlash := strings.Cut(image, "/")
	if !hasSlash {
		return "docker.io"
	}
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return first
	}
	return "docker.io"
}

// isPublicRegistry reports whether host is treated as not-needing-auth by the
// preflight check. The (future) preflight subcommand can extend the list via a
// CLI flag; today only Docker Hub (under its various host aliases) qualifies.
func isPublicRegistry(host string) bool {
	switch host {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return true
	}
	return false
}

// pullSecretsFromSpec returns the imagePullSecrets named in the PodSpec map.
func pullSecretsFromSpec(spec PodSpec) []string {
	refs, _ := spec["imagePullSecrets"].([]any)
	var out []string
	for _, r := range refs {
		m, _ := r.(map[string]any)
		if name, _ := m["name"].(string); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// serviceAccount is the (small) subset of v1.ServiceAccount we read: just the
// imagePullSecrets attached to it.
type serviceAccount struct {
	Metadata         ObjectMeta             `json:"metadata"`
	ImagePullSecrets []localObjectReference `json:"imagePullSecrets,omitempty"`
}

// localObjectReference matches v1.LocalObjectReference (Secret refs by name in
// the Pod's own namespace).
type localObjectReference struct {
	Name string `json:"name"`
}

// pullSecretsFromSA returns the imagePullSecrets attached to the named SA. A
// NotFound is surfaced via the underlying APIError so the caller can decide
// whether a missing SA is "nothing to inherit" or a hard error.
func pullSecretsFromSA(ctx context.Context, c *Client, namespace, name string) ([]string, error) {
	var sa serviceAccount
	path := fmt.Sprintf("/api/v1/namespaces/%s/serviceaccounts/%s", namespace, name)
	if err := c.do(ctx, http.MethodGet, path, nil, &sa); err != nil {
		return nil, err
	}
	var out []string
	for _, r := range sa.ImagePullSecrets {
		if r.Name != "" {
			out = append(out, r.Name)
		}
	}
	return out, nil
}

// collectPullSecretRefs merges the imagePullSecrets named on the PodSpec
// template with those on the ServiceAccount, de-duplicated and preserving
// PodSpec-first order. A missing SA is treated as "no inherited secrets" so
// the check still passes when only the PodSpec carries the reference.
func collectPullSecretRefs(ctx context.Context, c *Client, namespace string, spec PodSpec, saName string) ([]string, error) {
	refs := pullSecretsFromSpec(spec)
	saRefs, err := pullSecretsFromSA(ctx, c, namespace, saName)
	if err != nil && !IsNotFound(err) {
		return nil, fmt.Errorf("k8s: read ServiceAccount %s/%s: %w", namespace, saName, err)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(refs)+len(saRefs))
	for _, r := range append(refs, saRefs...) {
		if seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out, nil
}

// secret is the (small) subset of v1.Secret we read. Per upstream, .data is
// base64-encoded; we decode it ourselves to avoid pulling in client-go.
type secret struct {
	Metadata ObjectMeta        `json:"metadata"`
	Type     string            `json:"type"`
	Data     map[string]string `json:"data,omitempty"`
}

// dockerConfigJSON matches the .dockerconfigjson payload Kubernetes carries in
// a kubernetes.io/dockerconfigjson Secret. We only need the auths map's keys
// — those are the registry hosts the secret can authenticate to.
type dockerConfigJSON struct {
	Auths map[string]struct {
		Auth string `json:"auth,omitempty"`
	} `json:"auths"`
}

// secretCoversHost reports whether the Secret named s in ns has an auths entry
// for host. An unreadable or wrong-typed Secret returns an error so the caller
// can wrap it as ErrUnreadablePullSecret.
func secretCoversHost(ctx context.Context, c *Client, ns, name, host string) (bool, error) {
	var s secret
	path := fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", ns, name)
	if err := c.do(ctx, http.MethodGet, path, nil, &s); err != nil {
		return false, err
	}
	var dataKey string
	switch s.Type {
	case "kubernetes.io/dockerconfigjson":
		dataKey = ".dockerconfigjson"
	case "kubernetes.io/dockercfg":
		// Legacy: the payload is the auths map directly under .dockercfg
		// (no surrounding {"auths": ...} envelope).
		dataKey = ".dockercfg"
	default:
		return false, fmt.Errorf("secret type %q is not a docker registry secret", s.Type)
	}
	encoded, ok := s.Data[dataKey]
	if !ok {
		return false, fmt.Errorf("secret data missing key %s", dataKey)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false, fmt.Errorf("decode %s: %w", dataKey, err)
	}
	var hosts []string
	if dataKey == ".dockerconfigjson" {
		var cfg dockerConfigJSON
		if err := json.Unmarshal(decoded, &cfg); err != nil {
			return false, fmt.Errorf("decode dockerconfigjson: %w", err)
		}
		for h := range cfg.Auths {
			hosts = append(hosts, h)
		}
	} else {
		var legacy map[string]json.RawMessage
		if err := json.Unmarshal(decoded, &legacy); err != nil {
			return false, fmt.Errorf("decode dockercfg: %w", err)
		}
		for h := range legacy {
			hosts = append(hosts, h)
		}
	}
	for _, h := range hosts {
		if registryHostMatches(h, host) {
			return true, nil
		}
	}
	return false, nil
}

// registryHostMatches reports whether an auth-key h from a dockerconfigjson
// refers to the same registry as host. Auth keys are written in many shapes
// over the years — "host", "https://host", "https://host/v1/", and so on — so
// we strip scheme and trailing path before comparing.
func registryHostMatches(authKey, host string) bool {
	h := strings.TrimPrefix(authKey, "https://")
	h = strings.TrimPrefix(h, "http://")
	if i := strings.Index(h, "/"); i != -1 {
		h = h[:i]
	}
	if h == host {
		return true
	}
	if isPublicRegistry(h) && isPublicRegistry(host) {
		return true
	}
	return false
}
