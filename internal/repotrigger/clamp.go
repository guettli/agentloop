package repotrigger

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// DefaultServiceAccount is the restricted ServiceAccount repo-triggered Jobs run
// under when the operator does not override it. It is expected to be a minimal,
// tokenless SA distinct from agentloop's own.
const DefaultServiceAccount = "agentloop-repo-job"

// Policy is the operator-controlled clamp applied to every repo-triggered Job,
// independent of what the committed config asks for.
type Policy struct {
	// ServiceAccount is forced onto the pod (the config may not choose one).
	ServiceAccount string
	// AllowedRegistries, when non-empty, restricts container images to those
	// with one of these prefixes. Empty disables the registry check.
	AllowedRegistries []string
}

// clampablePodKeys are pod-level keys a committed config may NOT set, because
// each is a path to reading a Secret, escaping the namespace, or escalating.
var deniedPodKeys = []string{
	"volumes",
	"hostNetwork", "hostPID", "hostIPC", "hostAliases", "hostname",
	"serviceAccount", // deprecated alias for serviceAccountName
	"nodeName",
	"imagePullSecrets",
}

// deniedContainerKeys are per-container keys a committed config may NOT set.
var deniedContainerKeys = []string{
	"volumeMounts",
	"envFrom",
}

// Clamp deep-copies podSpec, rejects every denied field a committed config may
// not set, then forces the operator's ServiceAccount and
// automountServiceAccountToken=false. It returns the clamped pod spec, or a
// joined error naming every violation (so the operator sees all problems at
// once, and a pinned-but-unsafe config still cannot run).
//
// This is deliberately a deny-list backed by an allow-list gate: the config
// author supplies only a container image + command + plain env; anything that
// could reach a Secret, a host resource, or another identity is refused.
func Clamp(podSpec map[string]any, policy Policy) (map[string]any, error) {
	sa := policy.ServiceAccount
	if sa == "" {
		sa = DefaultServiceAccount
	}

	clamped, err := deepCopyMap(podSpec)
	if err != nil {
		return nil, fmt.Errorf("repotrigger: copy pod spec: %w", err)
	}

	var violations []error

	for _, k := range deniedPodKeys {
		if v, ok := clamped[k]; ok && !isEmpty(v) {
			violations = append(violations, fmt.Errorf("pod field %q is not allowed", k))
		}
		delete(clamped, k)
	}
	// serviceAccountName / automountServiceAccountToken are operator-forced: a
	// config that tries to set either (to anything but our SA) is rejected, not
	// silently overridden, so intent is never misread.
	if v, ok := clamped["serviceAccountName"]; ok {
		if s, _ := v.(string); s != "" && s != sa {
			violations = append(violations, fmt.Errorf("serviceAccountName may not be set (forced to %q)", sa))
		}
	}
	if v, ok := clamped["automountServiceAccountToken"]; ok {
		if b, _ := v.(bool); b {
			violations = append(violations, errors.New("automountServiceAccountToken may not be true"))
		}
	}

	violations = append(violations, clampContainers(clamped, "containers", policy)...)
	violations = append(violations, clampContainers(clamped, "initContainers", policy)...)
	violations = append(violations, clampContainers(clamped, "ephemeralContainers", policy)...)

	if len(violations) > 0 {
		sort.Slice(violations, func(i, j int) bool { return violations[i].Error() < violations[j].Error() })
		return nil, fmt.Errorf("repotrigger: policy clamp rejected job config: %w", errors.Join(violations...))
	}

	// Force the operator identity and no auto-mounted token.
	clamped["serviceAccountName"] = sa
	clamped["automountServiceAccountToken"] = false
	return clamped, nil
}

func clampContainers(pod map[string]any, key string, policy Policy) []error {
	raw, ok := pod[key]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return []error{fmt.Errorf("%s must be a list", key)}
	}
	var violations []error
	for i, c := range list {
		cm, ok := c.(map[string]any)
		if !ok {
			violations = append(violations, fmt.Errorf("%s[%d] must be a mapping", key, i))
			continue
		}
		label := containerLabel(cm, key, i)
		for _, dk := range deniedContainerKeys {
			if v, ok := cm[dk]; ok && !isEmpty(v) {
				violations = append(violations, fmt.Errorf("%s: field %q is not allowed", label, dk))
			}
		}
		violations = append(violations, clampEnv(cm, label)...)
		violations = append(violations, clampSecurityContext(cm, label)...)
		violations = append(violations, clampImage(cm, label, policy)...)
	}
	return violations
}

// clampEnv rejects env entries that pull from a Secret or ConfigMap via
// valueFrom; plain name/value env is fine.
func clampEnv(c map[string]any, label string) []error {
	raw, ok := c["env"]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return []error{fmt.Errorf("%s: env must be a list", label)}
	}
	var violations []error
	for _, e := range list {
		em, ok := e.(map[string]any)
		if !ok {
			continue
		}
		vf, ok := em["valueFrom"].(map[string]any)
		if !ok {
			continue
		}
		for _, k := range []string{"secretKeyRef", "configMapKeyRef"} {
			if _, bad := vf[k]; bad {
				name, _ := em["name"].(string)
				violations = append(violations, fmt.Errorf("%s: env %q may not use valueFrom.%s", label, name, k))
			}
		}
	}
	return violations
}

func clampSecurityContext(c map[string]any, label string) []error {
	sc, ok := c["securityContext"].(map[string]any)
	if !ok {
		return nil
	}
	var violations []error
	if b, _ := sc["privileged"].(bool); b {
		violations = append(violations, fmt.Errorf("%s: securityContext.privileged may not be true", label))
	}
	return violations
}

func clampImage(c map[string]any, label string, policy Policy) []error {
	if len(policy.AllowedRegistries) == 0 {
		return nil
	}
	img, _ := c["image"].(string)
	for _, reg := range policy.AllowedRegistries {
		if strings.HasPrefix(img, reg) {
			return nil
		}
	}
	return []error{fmt.Errorf("%s: image %q is not from an allowed registry", label, img)}
}

func containerLabel(c map[string]any, key string, i int) string {
	if name, ok := c["name"].(string); ok && name != "" {
		return fmt.Sprintf("container %q", name)
	}
	return fmt.Sprintf("%s[%d]", key, i)
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	case string:
		return t == ""
	default:
		return false
	}
}

func deepCopyMap(m map[string]any) (map[string]any, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}
