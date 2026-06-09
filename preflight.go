package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/k8s/preflight"
)

// preflightMode is how the scheduler reacts to preflight findings: "fail"
// aborts startup on any Fail check (default for scheduler/daemon), "warn"
// logs but continues, "off" skips preflight entirely. The CLI subcommand
// always runs in "fail" mode (its exit code reflects HasFailures).
type preflightMode string

const (
	preflightModeFail preflightMode = "fail"
	preflightModeWarn preflightMode = "warn"
	preflightModeOff  preflightMode = "off"
)

// newPreflightCmd implements: agentloop preflight [flags]
//
// Run on demand by an operator (`kubectl exec deploy/agentloop -- agentloop
// preflight`) to validate the worker Job templates of every configured loop
// against the live cluster, without launching any workers.
//
// Outside Kubernetes the command is a no-op (no cluster to validate against):
// it prints a single info line and exits 0 so smoke-test scripts that call it
// unconditionally stay happy.
func newPreflightCmd() *cobra.Command {
	var (
		loopDir, dataDir string
		jobTemplate      string
		workerBinary     string
	)
	cmd := &cobra.Command{
		Use:           "preflight",
		Short:         "Validate the worker Job template for every loop against the live cluster",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedData, err := resolveDataDir(loopDir, dataDir)
			if err != nil {
				return err
			}
			opts := schedulerOpts{
				LoopDir:      loopDir,
				DataDir:      resolvedData,
				JobTemplate:  jobTemplate,
				WorkerBinary: workerBinary,
			}
			report, ok, err := runPreflightForAllLoops(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if report == nil {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "preflight: not running inside Kubernetes; skipping")
				return nil
			}
			report.Print(cmd.OutOrStdout())
			if !ok {
				return errors.New("preflight: one or more checks failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&jobTemplate, "job-template", defaultJobTemplateConfigMap, "ConfigMap name holding the worker PodSpec template (in-cluster only)")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "path the worker Pod runs agentloop from; empty uses the leader's own path. Set to the inject-agentloop target (e.g. /agentloop-bin/agentloop) to validate the injected-binary convention")
	return cmd
}

// runPreflightForAllLoops loads every loop and runs preflight against the
// cluster, returning a combined Report. ok is false when at least one check
// failed; the report is nil when we are not running inside Kubernetes (so the
// caller can render a "skipped" message). It is shared by the CLI subcommand
// and the scheduler-startup wiring.
func runPreflightForAllLoops(ctx context.Context, opts schedulerOpts) (*preflight.Report, bool, error) {
	if !k8s.InCluster() {
		return nil, true, nil
	}
	client, err := k8s.NewInClusterClient()
	if err != nil {
		return nil, false, fmt.Errorf("preflight: %w", err)
	}
	tmpl, err := loadJobTemplateForPreflight(ctx, client, client.Namespace, opts.JobTemplate)
	if err != nil {
		if k8s.IsNotFound(err) {
			// No template ConfigMap → no worker Pods are scheduled here, so
			// there is nothing to validate. Report an OK so the operator sees
			// the absence acknowledged rather than silent.
			rep := &preflight.Report{Checks: []preflight.Check{{
				Name: "template", Status: preflight.StatusOK,
				Message: fmt.Sprintf("no Job template ConfigMap %q in namespace %q; nothing to preflight", opts.JobTemplate, client.Namespace),
			}}}
			return rep, true, nil
		}
		return nil, false, err
	}

	binary := opts.WorkerBinary
	if binary == "" {
		if exe, err := os.Executable(); err == nil {
			binary = exe
		}
	}

	configs, err := filepath.Glob(filepath.Join(opts.LoopDir, "*", "config.yaml"))
	if err != nil {
		return nil, false, err
	}
	if len(configs) == 0 {
		return nil, false, fmt.Errorf("preflight: no loops found in %s", opts.LoopDir)
	}

	combined := &preflight.Report{}
	for _, cfgPath := range configs {
		l, err := config.LoadLoop(filepath.Dir(cfgPath))
		if err != nil {
			combined.Checks = append(combined.Checks, preflight.Check{
				Name: "loop-config", Loop: filepath.Base(filepath.Dir(cfgPath)),
				Status: preflight.StatusFail, Message: fmt.Sprintf("could not load loop config: %v", err),
			})
			continue
		}
		acpxCfg, _ := agent.LoadConfig(filepath.Join(l.Dir, "acpx-config"))
		report := preflight.Run(ctx, client, preflight.Options{
			Namespace:       client.Namespace,
			LoopName:        l.Name,
			Template:        tmpl,
			WorkerImage:     l.Config.WorkerImage,
			Devcontainer:    l.Config.Devcontainer,
			AgentloopBinary: binary,
			Acpx:            acpxCfg,
		})
		combined.Checks = append(combined.Checks, report.Checks...)
	}
	return combined, !combined.HasFailures(), nil
}

// loadJobTemplateForPreflight fetches the operator-supplied worker PodSpec
// from the job-template ConfigMap. It mirrors the unexported loader the
// dispatcher uses, but lives here so the preflight path does not depend on
// the dispatcher's internal symbols.
func loadJobTemplateForPreflight(ctx context.Context, client *k8s.Client, namespace, name string) (k8s.PodSpec, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", namespace, name)
	if err := client.Get(ctx, path, &cm); err != nil {
		return nil, err
	}
	raw, ok := cm.Data["pod-spec.json"]
	if !ok {
		return nil, fmt.Errorf("preflight: job template %q has no pod-spec.json key", name)
	}
	var spec k8s.PodSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return nil, fmt.Errorf("preflight: decode pod-spec.json: %w", err)
	}
	if _, ok := spec["containers"]; !ok {
		return nil, fmt.Errorf("preflight: job template %q has no containers", name)
	}
	return spec, nil
}

// runStartupPreflight is the scheduler/daemon entrypoint into preflight. It
// runs the same checks the CLI subcommand runs, then applies the configured
// mode: fail aborts startup, warn logs and continues, off is a no-op.
func runStartupPreflight(ctx context.Context, opts schedulerOpts, mode preflightMode, out io.Writer) error {
	if mode == preflightModeOff {
		return nil
	}
	report, ok, err := runPreflightForAllLoops(ctx, opts)
	if err != nil {
		return fmt.Errorf("startup preflight: %w", err)
	}
	if report == nil {
		return nil
	}
	report.Print(out)
	if ok {
		log.Printf("preflight: all checks passed")
		return nil
	}
	switch mode {
	case preflightModeFail:
		return errors.New("preflight: one or more checks failed; refusing to start (use --preflight=warn to override)")
	case preflightModeWarn:
		log.Printf("preflight: continuing despite failed checks because --preflight=warn")
		return nil
	}
	return nil
}

// preflightModeFromFlag validates and parses the --preflight flag value.
func preflightModeFromFlag(s string) (preflightMode, error) {
	switch preflightMode(s) {
	case preflightModeFail, preflightModeWarn, preflightModeOff:
		return preflightMode(s), nil
	default:
		return "", fmt.Errorf("invalid --preflight=%q (want fail, warn or off)", s)
	}
}

// preflightDefaultErrWriter is the stderr-like sink the scheduler/daemon
// passes to runStartupPreflight, factored out so tests can capture the
// output without touching os.Stderr.
func preflightDefaultErrWriter() io.Writer {
	return os.Stderr
}
