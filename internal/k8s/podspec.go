package k8s

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/auth"
	"github.com/guettli/agentloop/internal/devcontainersshd"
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
	// EnvbuilderImage is the resolved (non-empty) envbuilder image used in
	// devcontainer mode.
	EnvbuilderImage string
	// EnvbuilderCacheRepo is the layer-cache repo used in devcontainer mode;
	// empty disables the layer cache.
	EnvbuilderCacheRepo string
	// EnvbuilderCacheSecret is the dockerconfigjson Secret for the layer
	// cache; empty means ghcr-pull.
	EnvbuilderCacheSecret string
	// PrebuiltImage, when set in devcontainer mode, is a prebuilt image of the
	// loop's devcontainer, run instead of building it (prebuild.go).
	PrebuiltImage string
	// GRPC, when non-nil, makes worker Pods PV-free (RunStore over gRPC) and
	// tells devcontainer Pods how to clone the repo.
	GRPC *GRPCWorkerConfig
}

// podEnv is the loop-wide environment of this dispatcher's Pods.
func (d *JobDispatcher) podEnv() podEnv {
	return podEnv{
		Template:              d.Template,
		LoopName:              d.LoopName,
		AgentloopBinary:       d.AgentloopBinary,
		WorkerImage:           d.WorkerImage,
		DefaultImage:          d.DefaultImage,
		Devcontainer:          d.Devcontainer,
		EnvbuilderImage:       d.envbuilderImage(),
		EnvbuilderCacheRepo:   d.EnvbuilderCacheRepo,
		EnvbuilderCacheSecret: d.EnvbuilderCacheSecret,
		PrebuiltImage:         d.prebuiltImage,
		GRPC:                  d.GRPC,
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
	// CloneCommit, when set, is checked out after the clone (the prebuild
	// builds the commit its key was computed at).
	CloneCommit string
	// CloneBranchEnv, when set, names an env var of the clone init container
	// that overrides the branch to clone (default Clone.HeadBranch). A
	// workspace's SandboxClaim sets it (#1516 B1).
	CloneBranchEnv string
	// Secrets selects which convention Secrets the Pod gets.
	Secrets secretAudience
}

// secretAudience selects the convention "-env" / "-files" Secrets of a Pod.
type secretAudience int

const (
	// workerSecrets: agentloop-worker-*, agentloop-repo-<loop>-*, and the
	// issue level (see conventionLevels).
	workerSecrets secretAudience = iota
	// workspaceSecrets: agentloop-workspace-*, agentloop-repo-<loop>-workspace-*
	// (see workspaceSecretLevels).
	workspaceSecrets
	// noConventionSecrets: none (the devcontainer prebuild Job).
	noConventionSecrets
)

func (a secretAudience) levels(loopName string, issueNumber int, suffix string) []secretLevel {
	switch a {
	case workspaceSecrets:
		return workspaceSecretLevels(loopName, suffix)
	case noConventionSecrets:
		return nil
	}
	return conventionLevels(loopName, issueNumber, suffix)
}

// workerRun is an agent run on an issue: `agentloop run-issue …` with the
// issue's env and, for a PV-free worker, the RunStore endpoint and token file.
// The init containers get them only when the forge token comes from the
// leader (shareLeaderForgeToken, #1623); otherwise their git credential
// helper reads the forge token from env.
func workerRun(binary, acpxConfigPath string, issue agent.Issue, spec agent.StartSpec, grpc *GRPCWorkerConfig) podRun {
	env := issueEnv(issue)
	if grpc != nil {
		env = append(env, runstoreEnv(grpc)...)
	}
	return podRun{
		Argv:    append([]string{binary}, runIssueArgs(issue, spec, acpxConfigPath, grpc)...),
		Env:     env,
		Issue:   issue,
		Spec:    spec,
		Clone:   grpc,
		Secrets: workerSecrets,
	}
}

// WorkspaceBranchEnv is the env var of a workspace's clone-repo init container
// that picks the branch to check out; a SandboxClaim sets it (#1516 B1).
const WorkspaceBranchEnv = "AGENTLOOP_WORKSPACE_BRANCH"

// workspaceCloneDir is where a workspace Pod's repo checkout lives, on the
// workspace's /data volume (a PVC since #1551).
const workspaceCloneDir = "/data/workspace"

// workspaceCloneMarker, in the checkout's .git, records a complete clone: a
// later Pod of the same workspace keeps the checkout (#1551).
const workspaceCloneMarker = "agentloop-workspace-cloned"

// workspaceArgv is a workspace Pod's main process: the image's sshd for the
// developer's IDE (#1516 A4), run as the devcontainer's user by
// devcontainersshd.Launcher, which every prebuilt devcontainer image has.
// Without it (an image envbuilder built at runtime, or no devcontainer), and
// should sshd exit, the container stays up for `kubectl exec`.
func workspaceArgv() []string {
	return []string{"sh", "-c", fmt.Sprintf(
		`if [ -x %[1]s ]; then %[1]s; echo "agentloop-sshd exited with $?; keeping the workspace up" >&2; `+
			`else echo "no %[1]s in this image (not a prebuilt devcontainer image); keeping the workspace up without sshd" >&2; fi; `+
			`exec sleep infinity`,
		devcontainersshd.Launcher)}
}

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
		CloneBranchEnv: WorkspaceBranchEnv,
		Argv:           workspaceArgv(),
		Spec:           agent.StartSpec{CloneDir: workspaceCloneDir},
		Clone:          env.GRPC,
		Secrets:        workspaceSecrets,
	}
}

// workspaceEnv derives a workspace's podEnv from the loop's: the same
// environment, minus what lets a developer shell reach credentials that were
// put there for agents, or tamper with what agents run.
//
//   - Every Secret the template itself references is dropped, from every
//     container and init container (sidecars share localhost and volumes with
//     the shell): envFrom secretRefs, env valueFrom.secretKeyRef, env values
//     built from those via $(VAR), and secret / projected / csi volumes with
//     their mounts — in fact every volume not on workspaceVolumeKinds, so a
//     PVC (e.g. the leader's repo-data) or a network share does not reach the
//     shell either. In production that is agentloop-secrets — forge tokens,
//     the SOPS age key, the token encryption key — and OTLP_JWT. The workspace
//     gets its own convention Secrets instead (workspaceSecretLevels), which
//     buildPodSpec adds after this.
//   - hostPath volumes become emptyDirs of the same name: the mounts stay valid,
//     but a developer cannot write into a cache (GOCACHE, npm) that agents on
//     the same node build from.
//   - No envbuilder layer cache: its push credential would land on the
//     workspace's /data, and a pushed layer would reach every agent build.
//   - No host access: hostNetwork/hostPID/hostIPC, privileged containers,
//     added capabilities beyond the runtime default set and raw block devices
//     are removed.
func workspaceEnv(env podEnv) (podEnv, error) {
	template, err := deepCopyPodSpec(env.Template)
	if err != nil {
		return podEnv{}, fmt.Errorf("k8s: copy pod template: %w", err)
	}
	isolateHostPathVolumes(template)
	dropTemplateSecrets(template)
	dropHostAccess(template)
	env.Template = template
	env.EnvbuilderCacheRepo = ""
	return env, nil
}

// workspaceVolumeKinds are the volume sources a workspace may keep from the
// template: Pod-local scratch, plain config, Pod metadata and images. Every
// other source — secret, projected (SA tokens), csi (secret stores), PVCs,
// network shares, … — is dropped with its mounts. hostPath is rewritten to
// emptyDir before this check (isolateHostPathVolumes).
var workspaceVolumeKinds = []string{"emptyDir", "configMap", "downwardAPI", "image", "ephemeral"}

// dropTemplateSecrets removes every Secret reference the template itself
// makes: every volume not on workspaceVolumeKinds (and its mounts), and in
// each container and init container the envFrom secretRefs, the env vars read
// via valueFrom.secretKeyRef and the env vars whose value interpolates one of
// those via $(NAME). Plain env values and ConfigMap refs stay.
func dropTemplateSecrets(spec PodSpec) {
	dropped := map[string]bool{}
	volumes, _ := spec["volumes"].([]any)
	var keptVolumes []any
	for _, raw := range volumes {
		v, _ := raw.(map[string]any)
		if !isWorkspaceVolume(v) {
			dropped[fmt.Sprint(v["name"])] = true
			continue
		}
		keptVolumes = append(keptVolumes, raw)
	}
	if volumes != nil {
		spec["volumes"] = keptVolumes
	}
	for _, key := range []string{"initContainers", "containers"} {
		list, _ := spec[key].([]any)
		for _, raw := range list {
			if c, _ := raw.(map[string]any); c != nil {
				dropContainerSecrets(c, dropped)
			}
		}
	}
}

func isWorkspaceVolume(v map[string]any) bool {
	for _, kind := range workspaceVolumeKinds {
		if v[kind] != nil {
			return true
		}
	}
	return false
}

// defaultCapabilities are the capabilities a workspace container may add back
// after dropping others: the Pod Security Standards "baseline" allowlist, i.e.
// containerd's default set minus NET_RAW. A template that drops ALL and adds
// one of these back (the job template's prep-cache adds CHOWN to own its cache
// dirs) asks for nothing a plain container would not have. Stripping them
// broke every workspace: prep-cache failed on chown and the Pod never got past
// its init containers. NET_RAW stays out: raw sockets in a developer shell
// allow spoofing on the Pod network, and baseline forbids adding it.
var defaultCapabilities = map[string]bool{
	"AUDIT_WRITE": true, "CHOWN": true, "DAC_OVERRIDE": true, "FOWNER": true,
	"FSETID": true, "KILL": true, "MKNOD": true, "NET_BIND_SERVICE": true,
	"SETFCAP": true, "SETGID": true, "SETPCAP": true, "SETUID": true,
	"SYS_CHROOT": true,
}

// dropHostAccess removes what reaches the node from inside the Pod: host
// namespaces at Pod level and, in every container and init container,
// privileged mode, added capabilities outside defaultCapabilities and raw
// block devices. A devcontainer workspace's envbuilder still runs as root
// (overlayDevcontainer sets that after this), as a worker's does, but
// unprivileged.
func dropHostAccess(spec PodSpec) {
	for _, key := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		delete(spec, key)
	}
	for _, key := range []string{"initContainers", "containers"} {
		list, _ := spec[key].([]any)
		for _, raw := range list {
			c, _ := raw.(map[string]any)
			if c == nil {
				continue
			}
			delete(c, "volumeDevices")
			sc, _ := c["securityContext"].(map[string]any)
			if sc == nil {
				continue
			}
			delete(sc, "privileged")
			if caps, _ := sc["capabilities"].(map[string]any); caps != nil {
				keepDefaultCapabilities(caps)
			}
		}
	}
}

// keepDefaultCapabilities filters caps["add"] down to defaultCapabilities.
// Names are compared without the optional CAP_ prefix and case-insensitively,
// as the runtimes accept both spellings.
func keepDefaultCapabilities(caps map[string]any) {
	add, _ := caps["add"].([]any)
	var kept []any
	for _, raw := range add {
		name, _ := raw.(string)
		if defaultCapabilities[strings.TrimPrefix(strings.ToUpper(name), "CAP_")] {
			kept = append(kept, name)
		}
	}
	if len(kept) == 0 {
		delete(caps, "add")
		return
	}
	caps["add"] = kept
}

// dropContainerSecrets is dropTemplateSecrets for one container; droppedVolumes
// names the volumes whose mounts must go too.
func dropContainerSecrets(c map[string]any, droppedVolumes map[string]bool) {
	if envFrom, ok := c["envFrom"].([]any); ok {
		var kept []any
		for _, raw := range envFrom {
			if ref, _ := raw.(map[string]any); ref != nil && ref["secretRef"] != nil {
				continue
			}
			kept = append(kept, raw)
		}
		c["envFrom"] = kept
		if len(kept) == 0 {
			delete(c, "envFrom")
		}
	}
	if envs, ok := c["env"].([]any); ok {
		droppedVars := map[string]bool{}
		for _, raw := range envs {
			e, _ := raw.(map[string]any)
			if from, _ := e["valueFrom"].(map[string]any); from != nil && from["secretKeyRef"] != nil {
				droppedVars[fmt.Sprint(e["name"])] = true
			}
		}
		var kept []any
		for _, raw := range envs {
			e, _ := raw.(map[string]any)
			if droppedVars[fmt.Sprint(e["name"])] || interpolatesAny(fmt.Sprint(e["value"]), droppedVars) {
				continue
			}
			kept = append(kept, raw)
		}
		c["env"] = kept
	}
	if mounts, ok := c["volumeMounts"].([]any); ok {
		var kept []any
		for _, raw := range mounts {
			if m, _ := raw.(map[string]any); m != nil && droppedVolumes[fmt.Sprint(m["name"])] {
				continue
			}
			kept = append(kept, raw)
		}
		c["volumeMounts"] = kept
	}
}

// interpolatesAny reports whether value references one of names via the
// Kubernetes $(NAME) env interpolation.
func interpolatesAny(value string, names map[string]bool) bool {
	for name := range names {
		if strings.Contains(value, "$("+name+")") {
			return true
		}
	}
	return false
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

// shareCloneCredentials gives the clone-repo init container, when there is
// one, the forge token the worker container has: the worker's envFrom and its
// env entries named like a forge token (auth.IsTokenEnvName, e.g. a
// GITHUB_TOKEN secretKeyRef). Its git credential helper reads that variable,
// so without it a private repo cannot be cloned. clone-repo runs before the
// agent and gets nothing the worker container does not already have, so this
// widens no access.
func shareCloneCredentials(spec PodSpec) {
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		return
	}
	c0, _ := containers[0].(map[string]any)
	if c0 == nil {
		return
	}
	inits, _ := spec["initContainers"].([]any)
	for _, raw := range inits {
		ic, _ := raw.(map[string]any)
		if ic == nil || ic["name"] != "clone-repo" {
			continue
		}
		if envFrom, ok := c0["envFrom"].([]any); ok && len(envFrom) > 0 {
			ic["envFrom"] = slices.Clone(envFrom)
		}
		env, _ := ic["env"].([]any)
		workerEnv, _ := c0["env"].([]any)
		for _, i := range cloneEnvIndexes(workerEnv) {
			env = append(env, maps.Clone(workerEnv[i].(map[string]any)))
		}
		if len(env) > 0 {
			ic["env"] = env
		}
	}
}

// cloneEnvIndexes returns, in order, the indexes of the env entries clone-repo
// needs: the forge-token ones, plus every entry one of those builds its value
// from via $(NAME) (transitively), so GITHUB_TOKEN="$(GH_PAT)" still resolves
// instead of reaching git as the literal "$(GH_PAT)".
func cloneEnvIndexes(env []any) []int {
	names := make([]string, len(env))
	values := make([]string, len(env))
	for i, e := range env {
		m, _ := e.(map[string]any)
		names[i], _ = m["name"].(string)
		values[i], _ = m["value"].(string)
	}
	picked := make([]bool, len(env))
	needed := map[string]bool{}
	for i, n := range names {
		if n != "" && auth.IsTokenEnvName(n) {
			picked[i] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range env {
			if !picked[i] {
				continue
			}
			for _, n := range names {
				if n != "" && !needed[n] && strings.Contains(values[i], "$("+n+")") {
					needed[n] = true
					changed = true
				}
			}
		}
		for i, n := range names {
			if needed[n] && !picked[i] {
				picked[i] = true
				changed = true
			}
		}
	}
	var out []int
	for i, p := range picked {
		if p {
			out = append(out, i)
		}
	}
	return out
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
	// Hand the Pod its optional convention "-env" Secrets (run.Secrets) as env
	// vars (envFrom) so operator-managed secrets reach the worker (and the
	// agent) without any secret value passing through the config DB or the
	// leader. Runs after the overlay, which preserves envFrom. See secrets.go.
	podSpec = injectSecretEnvFromLevels(podSpec, run.Secrets.levels(env.LoopName, run.Issue.Number, envSuffix))
	shareCloneCredentials(podSpec)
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
		podSpec = injectSecretVolumeLevels(podSpec, run.Secrets.levels(env.LoopName, run.Issue.Number, fileSuffix))
	}
	return podSpec, nil
}

// overlayRun lays run over the (already copied) template: coder/envbuilder
// in devcontainer mode, the plain main process otherwise.
func overlayRun(ctx context.Context, template PodSpec, env podEnv, run podRun) PodSpec {
	if env.Devcontainer {
		return overlayDevcontainer(ctx, template, env.devcontainerImages(), run)
	}
	return overlayPlain(template, env.WorkerImage, env.DefaultImage, run)
}

// devcontainerImages are env's images for overlayDevcontainer.
func (env podEnv) devcontainerImages() devcontainerImages {
	return devcontainerImages{
		Envbuilder:  env.EnvbuilderImage,
		Fallback:    env.WorkerImage,
		Default:     env.DefaultImage,
		CacheRepo:   env.EnvbuilderCacheRepo,
		CacheSecret: env.EnvbuilderCacheSecret,
		Prebuilt:    env.PrebuiltImage,
	}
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
	// RunStoreTokenSecs is the lifetime of the PV-free worker's RunStore
	// token (runStoreTokenSecs of the Job deadline). Required with GRPC.
	RunStoreTokenSecs int64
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
	// A worker runs an untrusted agent and never talks to the Kubernetes API,
	// so it must not hold a ServiceAccount token (issue #1541). The shipped
	// template names the leader's ServiceAccount, whose Role reads Secrets and
	// creates Jobs; forcing this off here keeps a template that still names that
	// ServiceAccount from handing its token to every agent. Workspaces and
	// prebuild Pods do the same.
	podSpec["automountServiceAccountToken"] = false
	// A PV-free worker winds down at (budget - DefaultWindDown) to snapshot the
	// environment before the wall (issue #1200). Set
	// terminationGracePeriodSeconds so Kubernetes does not SIGKILL mid-pack —
	// the default 30s is eaten by acpx's own 25s shutdownGrace.
	// JobDispatcher.WatchdogGrace carries the matching term into the Job
	// deadline, so the hard wall lands strictly after the wind-down + grace.
	if in.GRPC != nil {
		podSpec["terminationGracePeriodSeconds"] = workerTerminationGraceSecs
		if in.RunStoreTokenSecs <= 0 {
			return nil, fmt.Errorf("k8s: PV-free worker needs a RunStore token lifetime")
		}
		if err := injectRunStoreToken(podSpec, in.helperImage(), in.RunStoreTokenSecs); err != nil {
			return nil, err
		}
	}
	return podSpec, nil
}

// helperImage is the image for agentloop's own init containers: the daemon's,
// else the worker image, else the historical literal (same fallback as the
// clone init container).
func (in workerPodInput) helperImage() string {
	if in.DefaultImage != "" {
		return in.DefaultImage
	}
	if in.WorkerImage != "" {
		return in.WorkerImage
	}
	return "ghcr.io/guettli/agentloop:latest"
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
	if containers, _ := podSpec["containers"].([]any); len(containers) > 0 {
		if c0, _ := containers[0].(map[string]any); c0 != nil {
			addWorkspaceSSHPort(c0)
			if wsEnv.Devcontainer {
				addWorkspaceSetupScript(c0)
			}
		}
	}
	return podSpec, nil
}

// addWorkspaceSSHPort declares the sshd port on the workspace container,
// unless the template already declares that port or name (a duplicate would
// make the API server reject the SandboxTemplate).
func addWorkspaceSSHPort(c0 map[string]any) {
	ports, _ := c0["ports"].([]any)
	for _, raw := range ports {
		p, _ := raw.(map[string]any)
		if p["name"] == workspaceSSHPortName || fmt.Sprint(p["containerPort"]) == fmt.Sprint(devcontainersshd.Port) {
			return
		}
	}
	c0["ports"] = append(ports, map[string]any{
		"name": workspaceSSHPortName, "containerPort": int64(devcontainersshd.Port), "protocol": "TCP",
	})
}

// workspaceSetupScript is envbuilder's setup script for a devcontainer
// workspace: the sshd feature's root step (devcontainersshd.Prepare), when the
// image has it. envbuilder runs it as root, with the workspace user as
// TARGET_USER, before it switches to that user for the init script. A failure
// is logged and does not stop the workspace.
var workspaceSetupScript = fmt.Sprintf(
	`if [ -x %[1]s ]; then %[1]s || echo "agentloop-sshd-prepare failed with $?" >&2; fi`,
	devcontainersshd.Prepare)

// addWorkspaceSetupScript sets ENVBUILDER_SETUP_SCRIPT on the workspace
// container, running workspaceSetupScript before a setup script the template
// already has.
func addWorkspaceSetupScript(c0 map[string]any) {
	envs, _ := c0["env"].([]any)
	for _, raw := range envs {
		e, _ := raw.(map[string]any)
		if e["name"] != "ENVBUILDER_SETUP_SCRIPT" {
			continue
		}
		if v, ok := e["value"].(string); ok && e["valueFrom"] == nil {
			if v == "" {
				e["value"] = workspaceSetupScript
			} else {
				e["value"] = workspaceSetupScript + "; " + v
			}
		}
		// A valueFrom script is the operator's; leave it alone.
		return
	}
	c0["env"] = append(envs, envVar("ENVBUILDER_SETUP_SCRIPT", workspaceSetupScript))
}

// workspaceSSHPortName names the workspace container's sshd port.
const workspaceSSHPortName = "ssh"
