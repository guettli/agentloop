// Package preflight validates a worker Job template against the live cluster
// before the scheduler dispatches the first agent run. It exists because
// Kubernetes will happily accept a Job whose Pod references a ConfigMap that
// does not exist, an image from a private registry without a pull secret, or a
// HOME path that contains no agent credentials — and the scheduler will tick
// happily while every worker fails to start. Issue #203 was exactly that: a
// missing ConfigMap volume hid behind a quiet scheduler for hours.
//
// Preflight checks four things for each loop's worker template:
//
//  1. Every ConfigMap and Secret referenced by the PodSpec exists in the
//     namespace (volumes, projected sources, envFrom, env valueFrom).
//  2. The worker image is plausibly pullable: a public-registry image is
//     accepted; a private-registry image requires an imagePullSecrets[] entry
//     whose Secret exists and is of a docker-config type.
//  3. The inject-agentloop initContainer (if used) and the worker container
//     agree on where the agentloop binary lives — mounting the same volume at
//     the parent directory of the configured --worker-binary path.
//  4. The worker container's HOME env value resolves to a mount that can
//     plausibly hold agent credentials: a Secret/projected mount, a PVC, or a
//     path populated by an init container or envFrom Secret.
//
// Run returns a Report. Each Check is OK, Warn or Fail. Fail is reserved for
// configurations that will definitely break dispatch; Warn is for shapes that
// might work but are suspicious. The caller decides what to do with a Warn
// (the scheduler logs it; the CLI prints it).
package preflight

import (
	"context"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/k8s"
)

// Status is the outcome of a single preflight check.
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

// Check is one validation rule's result. Name is a stable identifier
// ("configmap-volume:loop"); Message is a one-line human summary; Detail is
// optional multi-line context.
type Check struct {
	Name    string
	Loop    string
	Status  Status
	Message string
	Detail  string
}

// Report groups every check produced by a single Run call. It is the top-level
// returned value so callers can decide whether to fail-fast (HasFailures) or
// just log everything (Print).
type Report struct {
	Checks []Check
}

// HasFailures reports whether any check is Fail. Warn does not count: a Warn
// is "might be wrong, look at this" and is for the operator to triage, not for
// the scheduler to refuse startup over.
func (r Report) HasFailures() bool {
	for _, c := range r.Checks {
		if c.Status == StatusFail {
			return true
		}
	}
	return false
}

// Print writes a human-readable summary to w. Failures come first so they are
// not lost in a long Warn/OK list.
func (r Report) Print(w io.Writer) {
	order := func(s Status) int {
		switch s {
		case StatusFail:
			return 0
		case StatusWarn:
			return 1
		default:
			return 2
		}
	}
	sorted := append([]Check(nil), r.Checks...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if order(sorted[i].Status) != order(sorted[j].Status) {
			return order(sorted[i].Status) < order(sorted[j].Status)
		}
		if sorted[i].Loop != sorted[j].Loop {
			return sorted[i].Loop < sorted[j].Loop
		}
		return sorted[i].Name < sorted[j].Name
	})
	for _, c := range sorted {
		loop := c.Loop
		if loop == "" {
			loop = "-"
		}
		_, _ = fmt.Fprintf(w, "[%s] %s loop=%s %s\n", strings.ToUpper(string(c.Status)), c.Name, loop, c.Message)
		if c.Detail != "" {
			for _, line := range strings.Split(strings.TrimRight(c.Detail, "\n"), "\n") {
				_, _ = fmt.Fprintf(w, "        %s\n", line)
			}
		}
	}
}

// Options carries the inputs Run needs. They are grouped in a struct so the
// scheduler and the CLI can build them the same way.
type Options struct {
	// Namespace is the namespace the worker Jobs run in. It is also where
	// referenced ConfigMaps and Secrets are looked up.
	Namespace string

	// LoopName labels every produced Check so a multi-loop report makes sense.
	LoopName string

	// Template is the worker PodSpec (already unmarshalled from the
	// pod-spec.json ConfigMap key by the dispatcher).
	Template k8s.PodSpec

	// WorkerImage, when set, overrides container[0].image in the template
	// (matches the dispatcher's per-loop override).
	WorkerImage string

	// Devcontainer mirrors the dispatcher's devcontainer flag: in that mode
	// the worker container image is the envbuilder image, and the
	// template image is treated as the envbuilder fallback image. Preflight
	// validates both as pullable images.
	Devcontainer bool

	// EnvbuilderImage is the envbuilder image used in devcontainer mode.
	// Empty falls back to k8s.DefaultEnvbuilderImage.
	EnvbuilderImage string

	// AgentloopBinary is the path the worker runs (the --worker-binary flag
	// or the leader's os.Executable() fallback). Preflight uses it to check
	// the inject-agentloop initContainer mounts a volume at the right
	// directory, and that the worker container also mounts that same volume.
	AgentloopBinary string

	// Acpx is the loop's acpx-config (already loaded by the caller). Used to
	// tailor the expected credential filename (.claude.json for "claude",
	// .codex/... for "codex", etc.) — see checkHome.
	Acpx *agent.Config
}

// Run executes every check defined by this package and returns a Report. It is
// a single round-trip helper: the API server is contacted only for direct
// existence lookups (no list, no watch).
func Run(ctx context.Context, client *k8s.Client, opts Options) Report {
	rep := Report{}
	if opts.Template == nil {
		rep.add(Check{Name: "template", Loop: opts.LoopName, Status: StatusFail,
			Message: "worker PodSpec template is empty (no pod-spec.json loaded)"})
		return rep
	}
	checkConfigMapAndSecretRefs(ctx, client, opts, &rep)
	checkImagePullability(ctx, client, opts, &rep)
	checkAgentloopBinaryPath(opts, &rep)
	checkHomeCredentials(opts, &rep)
	return rep
}

func (r *Report) add(c Check) {
	r.Checks = append(r.Checks, c)
}

// resourceRef is one ConfigMap- or Secret-shaped reference extracted from the
// PodSpec. Kind is "configmap" or "secret"; Origin is a short tag for the
// error message ("volume foo", "envFrom of container worker", …).
type resourceRef struct {
	Kind     string
	Name     string
	Origin   string
	Optional bool
}

// checkConfigMapAndSecretRefs walks the PodSpec for every place a Pod can
// reference a ConfigMap or a Secret, and verifies the named object exists.
// This is the check that would have caught issue #203 in seconds: the missing
// "agentloop-loop" ConfigMap volume.
func checkConfigMapAndSecretRefs(ctx context.Context, client *k8s.Client, opts Options, rep *Report) {
	refs := collectResourceRefs(opts.Template)
	for _, ref := range refs {
		var apiPath string
		switch ref.Kind {
		case "configmap":
			apiPath = fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", opts.Namespace, ref.Name)
		case "secret":
			apiPath = fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", opts.Namespace, ref.Name)
		default:
			continue
		}
		check := Check{
			Name: ref.Kind + "-ref:" + ref.Origin,
			Loop: opts.LoopName,
		}
		err := client.Get(ctx, apiPath, &struct{}{})
		switch {
		case err == nil:
			check.Status = StatusOK
			check.Message = fmt.Sprintf("%s %q exists (referenced by %s)", ref.Kind, ref.Name, ref.Origin)
		case k8s.IsNotFound(err) && ref.Optional:
			check.Status = StatusWarn
			check.Message = fmt.Sprintf("%s %q is missing but reference is marked optional (%s)", ref.Kind, ref.Name, ref.Origin)
		case k8s.IsNotFound(err):
			check.Status = StatusFail
			check.Message = fmt.Sprintf("%s %q referenced by %s does not exist in namespace %q", ref.Kind, ref.Name, ref.Origin, opts.Namespace)
			check.Detail = "The worker Pod will fail to start with FailedMount or CreateContainerConfigError. " +
				"Create the resource, or remove the reference from the worker template."
		default:
			check.Status = StatusWarn
			check.Message = fmt.Sprintf("could not verify %s %q (%s): %v", ref.Kind, ref.Name, ref.Origin, err)
		}
		rep.add(check)
	}
}

// collectResourceRefs walks every shape in PodSpec that can reference a
// ConfigMap or Secret. The PodSpec is a free-form map[string]any (see
// internal/k8s.PodSpec), so we navigate it defensively.
func collectResourceRefs(spec k8s.PodSpec) []resourceRef {
	var refs []resourceRef
	// volumes: configMap.name, secret.secretName, projected.sources[*].{configMap,secret}.name
	for _, v := range asSlice(spec["volumes"]) {
		vol := asMap(v)
		volName := asString(vol["name"])
		if cm := asMap(vol["configMap"]); cm != nil {
			refs = append(refs, resourceRef{
				Kind: "configmap", Name: asString(cm["name"]),
				Origin:   "volume " + quote(volName),
				Optional: asBool(cm["optional"]),
			})
		}
		if s := asMap(vol["secret"]); s != nil {
			refs = append(refs, resourceRef{
				Kind: "secret", Name: asString(s["secretName"]),
				Origin:   "volume " + quote(volName),
				Optional: asBool(s["optional"]),
			})
		}
		if p := asMap(vol["projected"]); p != nil {
			for _, src := range asSlice(p["sources"]) {
				m := asMap(src)
				if cm := asMap(m["configMap"]); cm != nil {
					refs = append(refs, resourceRef{
						Kind: "configmap", Name: asString(cm["name"]),
						Origin:   "projected volume " + quote(volName),
						Optional: asBool(cm["optional"]),
					})
				}
				if s := asMap(m["secret"]); s != nil {
					refs = append(refs, resourceRef{
						Kind: "secret", Name: asString(s["name"]),
						Origin:   "projected volume " + quote(volName),
						Optional: asBool(s["optional"]),
					})
				}
			}
		}
	}
	// containers + initContainers: envFrom[*].{configMapRef,secretRef}, env[*].valueFrom.{configMapKeyRef,secretKeyRef}.
	for _, group := range []string{"containers", "initContainers"} {
		for _, c := range asSlice(spec[group]) {
			cm := asMap(c)
			cname := asString(cm["name"])
			origin := group + " " + quote(cname)
			for _, ef := range asSlice(cm["envFrom"]) {
				efm := asMap(ef)
				if r := asMap(efm["configMapRef"]); r != nil {
					refs = append(refs, resourceRef{
						Kind: "configmap", Name: asString(r["name"]),
						Origin:   "envFrom of " + origin,
						Optional: asBool(r["optional"]),
					})
				}
				if r := asMap(efm["secretRef"]); r != nil {
					refs = append(refs, resourceRef{
						Kind: "secret", Name: asString(r["name"]),
						Origin:   "envFrom of " + origin,
						Optional: asBool(r["optional"]),
					})
				}
			}
			for _, e := range asSlice(cm["env"]) {
				em := asMap(e)
				vf := asMap(em["valueFrom"])
				if vf == nil {
					continue
				}
				ename := asString(em["name"])
				if r := asMap(vf["configMapKeyRef"]); r != nil {
					refs = append(refs, resourceRef{
						Kind: "configmap", Name: asString(r["name"]),
						Origin:   "env " + quote(ename) + " of " + origin,
						Optional: asBool(r["optional"]),
					})
				}
				if r := asMap(vf["secretKeyRef"]); r != nil {
					refs = append(refs, resourceRef{
						Kind: "secret", Name: asString(r["name"]),
						Origin:   "env " + quote(ename) + " of " + origin,
						Optional: asBool(r["optional"]),
					})
				}
			}
		}
	}
	// imagePullSecrets is checked by checkImagePullability, not here, because
	// "missing pull secret" depends on whether the image needs one.
	return dedupRefs(refs)
}

// dedupRefs collapses duplicate (kind, name, origin) tuples so a template
// referencing the same Secret twice does not produce two identical checks.
func dedupRefs(refs []resourceRef) []resourceRef {
	seen := map[string]bool{}
	var out []resourceRef
	for _, r := range refs {
		if r.Name == "" {
			continue
		}
		key := r.Kind + "|" + r.Name + "|" + r.Origin
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// publicRegistryHosts are container registry hosts whose images do not require
// an imagePullSecret. The list is conservative: a host not on this list is
// treated as private (and we require a pull secret), so adding a registry is
// safe but removing one risks false negatives.
var publicRegistryHosts = map[string]bool{
	"docker.io":            true,
	"index.docker.io":      true,
	"registry-1.docker.io": true,
	"ghcr.io":              true,
	"quay.io":              true,
	"gcr.io":               true,
	"registry.k8s.io":      true,
	"k8s.gcr.io":           true,
	"public.ecr.aws":       true,
	"mcr.microsoft.com":    true,
}

// checkImagePullability verifies each container image is plausibly pullable.
// "Plausibly" because we cannot exec a pull from outside the kubelet: we look
// at the registry host and at the declared imagePullSecrets, and we require
// the named pull secret to exist with a docker-config type. If the image is
// hosted on a known-public registry, no pull secret is required.
func checkImagePullability(ctx context.Context, client *k8s.Client, opts Options, rep *Report) {
	images := collectImages(opts)
	pullSecrets := asSlice(opts.Template["imagePullSecrets"])

	// First: validate every imagePullSecrets entry. A pull secret named in the
	// template but missing in the namespace is a Fail regardless of image: the
	// kubelet will reject the Pod with ImagePullBackOff.
	for _, ps := range pullSecrets {
		m := asMap(ps)
		name := asString(m["name"])
		if name == "" {
			continue
		}
		apiPath := fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", opts.Namespace, name)
		var sec struct {
			Type string `json:"type"`
		}
		check := Check{Name: "imagepull-secret:" + name, Loop: opts.LoopName}
		err := client.Get(ctx, apiPath, &sec)
		switch {
		case err == nil:
			if sec.Type == "kubernetes.io/dockerconfigjson" || sec.Type == "kubernetes.io/dockercfg" {
				check.Status = StatusOK
				check.Message = fmt.Sprintf("imagePullSecret %q exists (type=%s)", name, sec.Type)
			} else {
				check.Status = StatusWarn
				check.Message = fmt.Sprintf("imagePullSecret %q exists but has unexpected type %q (want kubernetes.io/dockerconfigjson)", name, sec.Type)
			}
		case k8s.IsNotFound(err):
			check.Status = StatusFail
			check.Message = fmt.Sprintf("imagePullSecret %q does not exist in namespace %q", name, opts.Namespace)
			check.Detail = "Workers will fail with ImagePullBackOff. Create the docker-config Secret or remove it from the worker template."
		default:
			check.Status = StatusWarn
			check.Message = fmt.Sprintf("could not verify imagePullSecret %q: %v", name, err)
		}
		rep.add(check)
	}

	// Second: validate each image either lives on a public registry or has at
	// least one pull secret declared.
	havePullSecret := false
	for _, ps := range pullSecrets {
		if asString(asMap(ps)["name"]) != "" {
			havePullSecret = true
			break
		}
	}
	for _, img := range images {
		check := Check{Name: "image-pullable:" + img.origin, Loop: opts.LoopName}
		host := registryHost(img.ref)
		if publicRegistryHosts[host] {
			check.Status = StatusOK
			check.Message = fmt.Sprintf("image %q is on public registry %s, no pull secret needed", img.ref, host)
		} else if havePullSecret {
			check.Status = StatusOK
			check.Message = fmt.Sprintf("image %q on %s has an imagePullSecret declared", img.ref, host)
		} else {
			check.Status = StatusFail
			check.Message = fmt.Sprintf("image %q on registry %q has no imagePullSecrets and is not on a known public registry", img.ref, host)
			check.Detail = "Workers will fail with ImagePullBackOff if the image is private. " +
				"Add imagePullSecrets[] to the worker template, or move the image to a public registry."
		}
		rep.add(check)
	}
}

// taggedImage pairs an image reference with a short tag identifying which
// container it came from, so checkImagePullability can produce useful messages.
type taggedImage struct {
	ref    string
	origin string // e.g. "container worker", "envbuilder"
}

// collectImages returns every container image preflight should check. In
// devcontainer mode the effective worker image is the envbuilder image (set by
// the dispatcher), with the operator-supplied image as the fallback — so both
// must be checked.
func collectImages(opts Options) []taggedImage {
	var out []taggedImage
	seen := map[string]bool{}
	add := func(ref, origin string) {
		if ref == "" {
			return
		}
		key := ref + "|" + origin
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, taggedImage{ref: ref, origin: origin})
	}
	// Walk container[0]'s image, applying the per-loop WorkerImage override
	// the dispatcher applies before submission. Container[0] is the worker.
	containers := asSlice(opts.Template["containers"])
	for i, c := range containers {
		m := asMap(c)
		img := asString(m["image"])
		origin := fmt.Sprintf("container %s", quote(asString(m["name"])))
		if i == 0 {
			if opts.Devcontainer {
				envbuilder := opts.EnvbuilderImage
				if envbuilder == "" {
					envbuilder = k8s.DefaultEnvbuilderImage
				}
				add(envbuilder, "envbuilder image (devcontainer mode)")
				if opts.WorkerImage != "" {
					add(opts.WorkerImage, "envbuilder fallback image (workerImage)")
				} else if img != "" {
					add(img, "envbuilder fallback image (template)")
				}
				continue
			}
			if opts.WorkerImage != "" {
				add(opts.WorkerImage, origin+" (workerImage override)")
				continue
			}
		}
		add(img, origin)
	}
	for _, c := range asSlice(opts.Template["initContainers"]) {
		m := asMap(c)
		add(asString(m["image"]), "initContainer "+quote(asString(m["name"])))
	}
	return out
}

// registryHost returns the registry hostname embedded in ref (e.g.
// "ghcr.io/foo/bar:1" → "ghcr.io"). The Docker reference grammar is "the
// portion before the first '/' is a hostname iff it contains '.' or ':' or is
// "localhost"; otherwise the image is implicitly on docker.io".
func registryHost(ref string) string {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) < 2 {
		return "docker.io"
	}
	head := parts[0]
	if strings.ContainsAny(head, ".:") || head == "localhost" {
		return head
	}
	return "docker.io"
}

// checkAgentloopBinaryPath validates the inject-agentloop init-container
// convention: when the worker template declares an init container named
// "inject-agentloop", it must mount an emptyDir at the parent directory of
// the configured --worker-binary path, and the worker container must mount
// the same volume at the same parent. Without this, the binary the init
// container writes is invisible to the worker.
//
// When no init container is present this check is OK with a note — the
// binary is assumed to be baked into the worker image at the configured path.
func checkAgentloopBinaryPath(opts Options, rep *Report) {
	if opts.AgentloopBinary == "" {
		return
	}
	binDir := path.Dir(opts.AgentloopBinary)
	initContainers := asSlice(opts.Template["initContainers"])
	var inject map[string]any
	for _, ic := range initContainers {
		m := asMap(ic)
		if asString(m["name"]) == "inject-agentloop" {
			inject = m
			break
		}
	}
	if inject == nil {
		rep.add(Check{
			Name:    "agentloop-binary",
			Loop:    opts.LoopName,
			Status:  StatusOK,
			Message: fmt.Sprintf("no inject-agentloop initContainer; assuming worker image carries %q", opts.AgentloopBinary),
		})
		return
	}

	injectMount, injectVolume := findVolumeMountAt(inject, binDir)
	if injectMount == nil {
		rep.add(Check{
			Name: "agentloop-binary", Loop: opts.LoopName, Status: StatusFail,
			Message: fmt.Sprintf("inject-agentloop initContainer has no volumeMount at %q (the parent of --worker-binary=%q)", binDir, opts.AgentloopBinary),
			Detail:  "The injected binary would never be visible to the worker. Add a volumeMount at the binary's parent directory.",
		})
		return
	}

	// Find the worker container and check it mounts the same volume at the
	// same path.
	containers := asSlice(opts.Template["containers"])
	if len(containers) == 0 {
		return
	}
	worker := asMap(containers[0])
	workerMount, _ := findVolumeMountAt(worker, binDir)
	if workerMount == nil || asString(workerMount["name"]) != injectVolume {
		rep.add(Check{
			Name: "agentloop-binary", Loop: opts.LoopName, Status: StatusFail,
			Message: fmt.Sprintf("worker container does not mount volume %q at %q (the inject-agentloop target)", injectVolume, binDir),
			Detail:  "The init-container writes the agentloop binary into a volume the worker does not see. Add a matching volumeMount to the worker container.",
		})
		return
	}

	rep.add(Check{
		Name: "agentloop-binary", Loop: opts.LoopName, Status: StatusOK,
		Message: fmt.Sprintf("inject-agentloop initContainer and worker share volume %q at %q", injectVolume, binDir),
	})
}

// findVolumeMountAt returns the first volumeMount on the given container
// whose mountPath equals (or is a parent of) target, plus its volume name.
// Equality is required for the binary-dir check: a mount higher up does not
// guarantee the file shows up at the right path.
func findVolumeMountAt(container map[string]any, target string) (map[string]any, string) {
	for _, vm := range asSlice(container["volumeMounts"]) {
		m := asMap(vm)
		if asString(m["mountPath"]) == target {
			return m, asString(m["name"])
		}
	}
	return nil, ""
}

// checkHomeCredentials reports whether the worker container's HOME env value
// resolves to a path that can plausibly hold agent credentials. The agent CLI
// reads its credentials from $HOME (see agent.getClaudeAccount and the
// upstream agent docs), so a HOME that points at a fresh emptyDir with
// nothing seeding it is the same fail as a missing ConfigMap: silent for the
// scheduler, fatal for the worker.
//
// Acceptable shapes:
//   - HOME mount source is a Secret, projected volume, or PVC (assumed seeded).
//   - HOME is on an emptyDir AND some initContainer mounts the same volume
//     (so it can write credentials).
//   - The worker container takes credentials from envFrom (the agent picks them
//     up as env vars instead of reading $HOME).
//
// Anything else is a Fail.
func checkHomeCredentials(opts Options, rep *Report) {
	containers := asSlice(opts.Template["containers"])
	if len(containers) == 0 {
		return
	}
	worker := asMap(containers[0])
	homePath := lookupEnv(asSlice(worker["env"]), "HOME")
	if homePath == "" {
		// HOME unset: the image's default applies. We cannot validate this
		// from outside the cluster — flag as a Warn so the operator knows
		// we couldn't check.
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusWarn,
			Message: "HOME is not set in the worker container env; preflight cannot verify credential storage",
			Detail:  "Set HOME explicitly in the worker container env, or run with --preflight-probe to verify in-cluster.",
		})
		return
	}

	homeMount, homeVolumeName := findVolumeMountForPath(worker, homePath)
	if homeMount == nil {
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusFail,
			Message: fmt.Sprintf("HOME=%q has no matching volumeMount in the worker container", homePath),
			Detail:  "Without a mount, HOME points at an ephemeral path inside the container image; agent credentials will not survive a Pod restart and are likely absent.",
		})
		return
	}

	// Find the volume by name to learn its source type.
	homeVolume := findVolumeByName(opts.Template, homeVolumeName)
	if homeVolume == nil {
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusFail,
			Message: fmt.Sprintf("HOME mount %q references volume %q which is not declared in spec.volumes", homePath, homeVolumeName),
		})
		return
	}

	// Classify the volume.
	kind, populated := classifyHomeVolume(homeVolume, opts.Template, homeVolumeName)
	credentialFile := expectedCredentialFile(opts.Acpx)
	switch {
	case kind == "secret", kind == "projected", kind == "persistentVolumeClaim":
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusOK,
			Message: fmt.Sprintf("HOME=%q is on a %s volume — assumed pre-seeded with %s", homePath, kind, credentialFile),
		})
	case kind == "emptyDir" && populated:
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusOK,
			Message: fmt.Sprintf("HOME=%q is on an emptyDir written by an initContainer", homePath),
		})
	case kind == "emptyDir" && hasEnvFromSecret(worker):
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusWarn,
			Message: fmt.Sprintf("HOME=%q is a bare emptyDir, but envFrom Secret(s) may supply credentials via env", homePath),
			Detail:  "Agents that read $HOME/" + credentialFile + " (e.g. claude) will not find their credentials; agents that read env vars (e.g. codex with API keys) will work.",
		})
	case kind == "emptyDir":
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusFail,
			Message: fmt.Sprintf("HOME=%q is a bare emptyDir with no initContainer populating it and no envFrom Secret", homePath),
			Detail:  "Agent credentials at $HOME/" + credentialFile + " will be missing. Either mount a Secret/PVC at HOME, or add an initContainer that writes the credentials.",
		})
	default:
		rep.add(Check{
			Name: "home-credentials", Loop: opts.LoopName, Status: StatusWarn,
			Message: fmt.Sprintf("HOME=%q is on an unrecognised volume kind %q; preflight cannot validate credentials", homePath, kind),
		})
	}
}

// classifyHomeVolume returns the volume's source kind ("secret", "emptyDir",
// "persistentVolumeClaim", "projected", "configMap", "hostPath", "") and, for
// emptyDir, whether any initContainer mounts the same volume (i.e. could be
// writing into it).
func classifyHomeVolume(volume map[string]any, spec k8s.PodSpec, volumeName string) (kind string, populated bool) {
	for _, k := range []string{"secret", "projected", "persistentVolumeClaim", "configMap", "hostPath", "emptyDir"} {
		if _, ok := volume[k]; ok {
			kind = k
			break
		}
	}
	if kind == "emptyDir" {
		for _, ic := range asSlice(spec["initContainers"]) {
			m := asMap(ic)
			for _, vm := range asSlice(m["volumeMounts"]) {
				if asString(asMap(vm)["name"]) == volumeName {
					populated = true
					break
				}
			}
		}
	}
	return kind, populated
}

// findVolumeMountForPath returns the most-specific volumeMount whose mountPath
// is the prefix path of target. "Most specific" = longest matching mountPath.
// This matters for HOME=/home/agentloop when the worker mounts /home/agentloop
// (exact) vs. just / (parent) — we want the exact match.
func findVolumeMountForPath(container map[string]any, target string) (map[string]any, string) {
	var best map[string]any
	bestName := ""
	bestLen := -1
	for _, vm := range asSlice(container["volumeMounts"]) {
		m := asMap(vm)
		mp := asString(m["mountPath"])
		if mp == "" {
			continue
		}
		if mp == target || strings.HasPrefix(target, strings.TrimRight(mp, "/")+"/") {
			if len(mp) > bestLen {
				best = m
				bestName = asString(m["name"])
				bestLen = len(mp)
			}
		}
	}
	return best, bestName
}

// findVolumeByName returns the volumes[] entry with the given name.
func findVolumeByName(spec k8s.PodSpec, name string) map[string]any {
	for _, v := range asSlice(spec["volumes"]) {
		m := asMap(v)
		if asString(m["name"]) == name {
			return m
		}
	}
	return nil
}

// lookupEnv returns the value of the named entry in a PodSpec env list, or "".
func lookupEnv(env []any, name string) string {
	for _, e := range env {
		m := asMap(e)
		if asString(m["name"]) == name {
			return asString(m["value"])
		}
	}
	return ""
}

// hasEnvFromSecret reports whether the container has at least one envFrom
// entry pulling from a Secret.
func hasEnvFromSecret(container map[string]any) bool {
	for _, ef := range asSlice(container["envFrom"]) {
		if asMap(asMap(ef)["secretRef"]) != nil {
			return true
		}
	}
	return false
}

// expectedCredentialFile names the agent-specific credential file under
// $HOME the worker is expected to read. Used in human-readable messages only;
// the file's presence is not checked here (the probe mode would do that).
func expectedCredentialFile(cfg *agent.Config) string {
	if cfg == nil {
		return "<agent>-credentials"
	}
	switch strings.ToLower(cfg.Agent) {
	case "claude":
		return ".claude.json"
	case "codex":
		return ".codex/auth.json"
	case "gemini":
		return ".gemini/credentials"
	default:
		return cfg.Agent + "-credentials"
	}
}

// quote wraps a string in double-quotes for inclusion in user-facing messages.
// Empty strings stay empty so the surrounding text reads naturally.
func quote(s string) string {
	if s == "" {
		return "<unnamed>"
	}
	return `"` + s + `"`
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}
