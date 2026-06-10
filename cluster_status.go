package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui"
)

// defaultClusterStatusNamespace is the namespace the cluster-status command
// queries when neither --namespace nor the kubeconfig context's namespace is
// set. Matches the namespace used in contrib/k8s/agentloop.yaml.
const defaultClusterStatusNamespace = "agentloop"

// defaultClusterStatusLeaseName mirrors scheduler.go's defaultLeaseName: the
// coordination Lease the scheduler campaigns on (and which the cluster-status
// command reads to resolve the leader Pod).
const defaultClusterStatusLeaseName = "agentloop"

// defaultClusterStatusSelector is the label selector used as a fallback when
// the Lease is absent (single-replica daemon mode). Matches the Deployment
// label in the recommended manifest.
const defaultClusterStatusSelector = "app=agentloop"

// defaultClusterStatusPort is the in-Pod port the daemon's HTTP server listens
// on by default (matches `daemon --addr 127.0.0.1:8080`).
const defaultClusterStatusPort = 8080

// newClusterStatusCmd implements: agentloop cluster-status [flags]
//
// cluster-status reaches out to a Kubernetes cluster from a laptop (not from
// inside a Pod), resolves the leader Pod via its coordination Lease, and
// renders the daemon's /api/v1/summary numbers as a human table.
//
// The companion to `agentloop status` (which only works inside the Pod): this
// command is what an operator runs locally to answer "is the loop healthy
// right now?" without `kubectl exec`. See issue #268.
func newClusterStatusCmd() *cobra.Command {
	var (
		kubeconfig  string
		contextName string
		namespace   string
		leaseName   string
		selector    string
		port        int
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:           "cluster-status",
		Short:         "Print the agentloop leader's current state (run from outside the cluster)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()

			client, err := k8s.NewClientFromKubeconfig(kubeconfig, contextName)
			if err != nil {
				return err
			}
			ns := resolveClusterStatusNamespace(namespace, client.Namespace)

			leader, err := client.FindLeaderPod(ctx, ns, leaseName, selector)
			if err != nil {
				return err
			}

			var summary webui.SummaryAPI
			if err := client.PodProxyGet(ctx, leader, port, "/api/v1/summary", &summary); err != nil {
				return fmt.Errorf("pod-proxy GET /api/v1/summary on %s/%s: %w",
					leader.Namespace, leader.Pod, err)
			}

			if asJSON {
				return writeSummaryJSON(cmd.OutOrStdout(), summary)
			}
			return writeSummaryTable(cmd.OutOrStdout(), leader, summary)
		},
	}
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "path to the kubeconfig file (default: $KUBECONFIG or ~/.kube/config)")
	cmd.Flags().StringVar(&contextName, "context", "", "kubeconfig context to use (default: current-context)")
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace to query (default: kubeconfig namespace, or "+defaultClusterStatusNamespace+")")
	cmd.Flags().StringVar(&leaseName, "lease-name", defaultClusterStatusLeaseName, "coordination Lease name to look up the leader Pod")
	cmd.Flags().StringVar(&selector, "selector", defaultClusterStatusSelector, "label selector used to find the leader Pod when no Lease is present")
	cmd.Flags().IntVar(&port, "port", defaultClusterStatusPort, "in-Pod HTTP port to proxy to")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit raw JSON instead of the human table")
	return cmd
}

// resolveClusterStatusNamespace picks the namespace to query. Explicit
// --namespace wins; otherwise the kubeconfig's namespace; otherwise the
// agentloop default. Mirrors kubectl's resolution order so the command feels
// familiar.
func resolveClusterStatusNamespace(flagNS, kubeconfigNS string) string {
	if flagNS != "" {
		return flagNS
	}
	if kubeconfigNS != "" {
		return kubeconfigNS
	}
	return defaultClusterStatusNamespace
}

// writeSummaryJSON re-encodes the payload so the operator can pipe it into
// jq. We re-marshal rather than streaming bytes because PodProxyGet has
// already decoded the response into the struct.
func writeSummaryJSON(w io.Writer, s webui.SummaryAPI) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(s)
}

// writeSummaryTable renders the per-loop numbers as a compact table. The
// columns mirror the dashboard's summary strip so an operator can switch
// between the CLI and the Web UI without re-learning the bucket names. All
// writes go through a tinyWriter that records the first error so the
// formatting code stays readable — a stdout write almost never fails, but
// the linter still requires the return values to be checked.
func writeSummaryTable(w io.Writer, leader k8s.LeaderRef, s webui.SummaryAPI) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	tiny := &tinyWriter{w: tw}

	id := s.Leader.Identity
	if id == "" {
		id = leader.Pod
	}
	tiny.printf("Leader: %s (namespace %s, via %s)\n",
		id, leader.Namespace, leader.Source)
	tiny.printf("Now:    %s\n", s.Now.Format(time.RFC3339))

	if s.GlobalLock.Held {
		state := "stale"
		if s.GlobalLock.Live {
			state = "live"
		}
		tiny.printf("Global lock: %s (PID %d, match %q)\n",
			state, s.GlobalLock.PID, s.GlobalLock.Match)
	} else {
		tiny.printf("Global lock: free\n")
	}
	tiny.printf("\n")

	tiny.printf("LOOP\tTOTAL\tRUNNING\tAWAITING-CI\tFAILED-24H\tDONE\tSTALE-LOCKS\tBADGE\tCOOLDOWN\n")
	if len(s.Loops) == 0 {
		tiny.printf("(no loops)\n")
	}
	for _, l := range s.Loops {
		tiny.printf("%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n",
			l.Name,
			l.Summary.Total,
			l.Summary.Running,
			l.Summary.AwaitingCI,
			l.Summary.Failed24h,
			l.Summary.Done,
			l.Summary.StaleLocks,
			formatBadge(l.Badge),
			formatCooldown(l.Cooldown, s.Now),
		)
	}
	tiny.printf("TOTAL\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t—\n",
		s.Totals.Total,
		s.Totals.Running,
		s.Totals.AwaitingCI,
		s.Totals.Failed24h,
		s.Totals.Done,
		s.Totals.StaleLocks,
		s.Totals.Health(),
	)
	if tiny.err != nil {
		return tiny.err
	}
	return tw.Flush()
}

// tinyWriter is the same shape as status.go's statusWriter: it records the
// first write error so the rendering helpers above can stay free of error
// plumbing. Duplicated here (rather than exported) to keep both inspectors
// independent of each other.
type tinyWriter struct {
	w   io.Writer
	err error
}

func (t *tinyWriter) printf(format string, args ...any) {
	if t.err != nil {
		return
	}
	_, t.err = fmt.Fprintf(t.w, format, args...)
}

// formatBadge collapses a LoopBadge into one cell. The count is suppressed
// for "stale" so the column is not noisy with zeros.
func formatBadge(b webui.LoopBadge) string {
	if b.Kind == "" {
		return "—"
	}
	if b.Kind == "stale" {
		return b.Kind
	}
	return fmt.Sprintf("%s (%d)", b.Kind, b.Count)
}

// formatCooldown renders the cooldown cell. An absent cooldown is "—"; an
// active one shows the remaining wait; an expired one (the file is still
// there but its until is in the past) is labelled "expired".
func formatCooldown(c webui.CooldownView, now time.Time) string {
	if !c.Held {
		return "—"
	}
	if now.Before(c.Until) {
		return fmt.Sprintf("until %s (in %s)",
			c.Until.Format(time.RFC3339), c.Until.Sub(now).Round(time.Second))
	}
	return fmt.Sprintf("expired at %s", c.Until.Format(time.RFC3339))
}

