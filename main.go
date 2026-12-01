// Command agentloop runs agents on issues inside a Kubernetes cluster.
//
// agentloop is invoked as a long-lived process (the `daemon` subcommand)
// running inside a Pod. Configuration lives in the config
// database (SQLite; see internal/configdb and issue #661); runtime state
// (clones and per-issue metadata) lives in repo-data/.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	// Embed the IANA time-zone database in the binary. The daemon must
	// resolve named zones like Europe/Berlin when parsing an Anthropic
	// weekly-limit reset ("resets Aug 24, 3pm (Europe/Berlin)", issue #1145);
	// the node:22-slim runtime image ships without /usr/share/zoneinfo, so
	// without this embed time.LoadLocation would fail and the reset would
	// silently fall back to a 30-minute retry loop.
	_ "time/tzdata"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/devclient"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/logging"
	"github.com/guettli/agentloop/internal/runstore"
	"github.com/guettli/agentloop/internal/tracing"
)

// defaultDataDirInCluster is the path used for --repo-data when the process
// runs inside a Kubernetes Pod: the repo-data PVC mount the daemon is started
// with. Without it the read-only companion commands (`retro`, `status`) that
// an operator runs via `kubectl exec` resolve the XDG cache path instead —
// which does not exist in the Pod — and silently report an empty cluster
// (issue #971).
const defaultDataDirInCluster = "/data/agentloop"

// dataDirFlagHelp is the trailing default-clause shown in --repo-data flag help.
// Kept short so flag usage lines stay readable.
const dataDirFlagHelp = "/data/agentloop in a Pod; $XDG_CACHE_HOME/agentloop/default otherwise"

// globalLockFile is the basename of the historical single-tick lockfile
// under repo-data/. The K8s deployment uses a Lease for cross-replica
// exclusion, so nothing in this binary creates the file any more — but
// `agentloop status` still surfaces a stale one if it is present in the data
// directory (e.g. left over from a previous local run).
const globalLockFile = "agentloop.lock"

func main() {
	if len(os.Args) > 1 && os.Args[1] == envbuilderBuildCmd {
		os.Exit(runEnvbuilderBuild(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == devcontainerSSHDCmd {
		os.Exit(runDevcontainerSSHD(os.Args[2:]))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Logging first: everything below it wants to be able to report failure.
	// Records go to stderr and, when an OTLP endpoint is configured, to the
	// otelhouse gateway as well.
	_, flushLogs := logging.Setup(ctx)

	// A telemetry endpoint that is unreachable or misconfigured must not keep agentloop
	// down — telemetry is not a dependency of doing the work. Setup is also a
	// no-op when OTEL_EXPORTER_OTLP_ENDPOINT is unset, which is the normal case
	// for the local subcommands.
	flushTraces, err := tracing.Setup(ctx)
	if err != nil {
		slog.WarnContext(ctx, "tracing disabled", "err", err)
	}

	runErr := newRootCmd().ExecuteContext(ctx)

	// Flush on the way out, on both the success and the failure path. This
	// cannot be a defer: os.Exit below skips them.
	//
	// The flush context is detached from ctx on purpose. ctx is already
	// cancelled by the time we get here on SIGTERM — which is exactly when
	// there are spans worth keeping — and exporting with a cancelled context
	// fails instantly and drops the whole batch.
	if err := flushTraces(context.WithoutCancel(ctx)); err != nil {
		slog.ErrorContext(ctx, "flushing traces on shutdown failed", "err", err)
	}
	// Logs flush last, so anything the trace flush reported still gets shipped.
	if err := flushLogs(context.WithoutCancel(ctx)); err != nil {
		slog.ErrorContext(ctx, "flushing logs on shutdown failed", "err", err)
	}

	// The metric readers are flushed by whoever built the Registry (see
	// daemon.go / serve.go). They own it and already have a scope to defer in,
	// so there is no process-global list of registries for main to walk.

	if runErr != nil {
		slog.ErrorContext(ctx, "agentloop failed", "err", runErr)
		os.Exit(1)
	}
}

// newRootCmd returns the top-level "agentloop" command. It requires a
// subcommand: the runtime model is Kubernetes-only, so there is no bare-tick
// mode — operators run `agentloop daemon`.
func newRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agentloop",
		Short: "Run agents on issues (Kubernetes only)",
		// Cobra would otherwise print the usage block and a duplicate "Error:"
		// line for every RunE failure. main() already reports the error (and
		// exits non-zero), and most failures are not usage errors.
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
	}

	cmd.AddCommand(
		newInitCmd(),
		newStatusCmd(),
		newClusterStatusCmd(),
		newServeCmd(),
		newPasskeyCmd(),
		newGitCredentialCmd(),
		newGitHubAppCmd(),
		newForgeTokenCmd(),
		newDaemonCmd(),
		newVersionCmd(),
		newRunIssueCmd(),
		newWebhookCmd(),
		newDoctorCmd(),
		newConfigCmd(),
		newRepoCmd(),
		newRetroCmd(),
		newTriageCmd(),
		devclient.NewSSHProxyCmd(),
		devclient.NewLoginCmd(),
	)
	return cmd
}

// newVersionCmd prints the build version, commit and start time of this
// binary. The same data is exposed in the Web UI footer, but a CLI flag is
// useful when the operator is shelled into the container.
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print build version, commit and start time",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), buildinfo.Get().String())
			return err
		},
	}
}

// newGitCredentialCmd implements the git credential-helper protocol. Git
// invokes us as "agentloop git-credential <get|store|erase>" via the
// credential.helper value installed by helperCmd().
func newGitCredentialCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "git-credential <get|store|erase>",
		Short:         "Git credential helper (invoked by git, not by users)",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if runstore.ForgeTokenFromLeader() {
				return gitcred.RunWith(args[0], os.Stdin, os.Stdout, leaderTokenFor(cmd.Context()))
			}
			return gitcred.Run(args[0], os.Stdin, os.Stdout)
		},
	}
}

// helperCmd is the credential.helper value installed into each clone. The
// leading "!" tells git to run it as a shell command; the agentloop path is
// single-quoted so a path with spaces still parses.
//
// os.Executable() on Linux returns an absolute path (readlink of
// /proc/self/exe), and we validate that: a bare name would be resolved by git
// through $PATH and drift silently the moment the resolving directory changes
// (issue #603). A failure here is fatal because every authenticated git op on
// a private repo depends on the resulting helper — silently returning "" would
// let the worker start and abort during git setup, exactly the empty-output /
// watchdog-restart loop the issue is fixing.
func helperCmd() string {
	exe, err := os.Executable()
	if err != nil {
		slog.Error("resolve own path for git credential helper failed", "err", err)
		os.Exit(1)
	}
	if !filepath.IsAbs(exe) {
		slog.Error("own binary path is not absolute; git credential helper needs an absolute path", "path", exe)
		os.Exit(1)
	}
	return helperCmdForPath(exe)
}

// helperCmdForPath renders the git credential.helper shell-callback for a
// specific absolute agentloop binary path. Used for helperCmd() (the leader's
// own path) and for the worker-side helper installed into each clone, which
// must use the --worker-binary path so it resolves inside a devcontainer worker
// whose image lacks the leader's /usr/local/bin/agentloop.
func helperCmdForPath(exe string) string {
	return "!'" + exe + "' git-credential"
}

// workerHelperCmd returns the credential.helper to INSTALL into each clone for
// the WORKER to invoke on push. It uses the --worker-binary path so the helper
// binary resolves inside a devcontainer worker (whose envbuilder image does not
// carry the leader's binary path). An empty/non-absolute workerBinary falls
// back to the leader's own path: in non-devcontainer mode the worker runs the
// same image as the leader, so the two paths coincide and behaviour is
// unchanged. The leader's own transient git ops keep using helperCmd() via
// clone.CredArgs, so they are unaffected by this.
func workerHelperCmd(workerBinary string) string {
	if filepath.IsAbs(workerBinary) {
		return helperCmdForPath(workerBinary)
	}
	return helperCmd()
}

// registerPasskeyFlags registers the passkey (WebAuthn) sign-in flags on cmd,
// binding them to rpID (the domain sign-in is bound to — the WebAuthn Relying
// Party ID) and rpName (the display name shown in the passkey prompt).
func registerPasskeyFlags(cmd *cobra.Command, rpID, rpName *string) {
	cmd.Flags().StringVar(rpID, "passkey-domain", "localhost", "domain passkey sign-in is bound to (the WebAuthn Relying Party ID; effective domain, no scheme/port)")
	cmd.Flags().StringVar(rpName, "passkey-display-name", "AgentLoop", "display name shown in the platform passkey prompt (the WebAuthn Relying Party name)")
}

// resolveDataDir returns the runtime data dir to use. An explicit dataDir is
// returned as-is; an empty dataDir resolves to the PVC mount in a Pod and to
// the XDG cache default outside one — mirroring resolveConfigDBPath so both
// halves of the runtime state are found by the same rule.
func resolveDataDir(dataDir string) (string, error) {
	if dataDir != "" {
		return dataDir, nil
	}
	if k8s.InCluster() {
		return defaultDataDirInCluster, nil
	}
	return defaultDataDir()
}

// defaultDataDir returns "$XDG_CACHE_HOME/agentloop/default" (falling back to
// "$HOME/.cache/agentloop/default" when XDG_CACHE_HOME is unset). Previously
// the name was derived from the repo dir's parent; with the v2 config-in-DB
// cutover (issue #687) there is no repo dir any more, and operators pass
// --repo-data explicitly in every Kubernetes deployment.
func defaultDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve $HOME: %w", err)
	}
	cache := os.Getenv("XDG_CACHE_HOME")
	if cache == "" {
		cache = filepath.Join(home, ".cache")
	}
	return filepath.Join(cache, "agentloop", "default"), nil
}
