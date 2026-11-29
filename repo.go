package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/devclient"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// repoAPITimeout bounds the single Create-repo request. Onboarding (webhook
// install + label creation + write-access probe) runs synchronously inside the
// handler and talks to the forge, so the ceiling is generous — but bounded, so
// an automation run does not hang forever against an unreachable daemon.
const repoAPITimeout = 60 * time.Second

// envRepoServer / envRepoToken name the environment variables the `repo add`
// command falls back to when --server / --token are not passed. Reading the
// token from the environment keeps the secret out of shell history and process
// listings, matching the recipe documented in docs/api.md.
const (
	envRepoServer = devclient.EnvServer
	envRepoToken  = devclient.EnvToken
)

// repoAddOptions collects every `repo add` flag so building the request body is
// a pure function of the parsed flags (testable without cobra).
type repoAddOptions struct {
	server         string
	token          string
	repoURL        string
	usernames      []string
	botUsernames   []string
	mentionBot     string
	exclusionLabel []string
	workerImage    string
	devcontainer   bool
	webhookSecret  string
	acpxConfigFile string
	noSeedPrompts  bool
}

// newRepoCmd returns the `agentloop repo` command group. Unlike the `config`
// subtree (which reads config.db directly), `repo add` drives the running
// daemon's REST API so the create goes through the exact same validated,
// onboarding-and-rollback path the Web UI's "Add repo" flow uses (issue #1335).
func newRepoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "repo",
		Short:         "Manage repos through the running daemon's API",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newRepoAddCmd())
	return cmd
}

// newRepoAddCmd implements: agentloop repo add <name> --repo-url … [flags].
//
// It POSTs to /api/v1/repos on the daemon named by --server (or
// $AGENTLOOP_SERVER), authenticated with the bearer token from --token (or
// $AGENTLOOP_TOKEN). The server runs validation, forge onboarding and rollback;
// this command only marshals the body and maps the response status to a clear
// CLI error, so an automated caller never lands on a half-configured repo.
func newRepoAddCmd() *cobra.Command {
	var opts repoAddOptions
	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Create a repo via the daemon API (webhook, labels, bot invite)",
		Long: "Create a repo by calling the running daemon's POST /api/v1/repos.\n\n" +
			"This is the automation equivalent of the Web UI's \"Add repo\" flow: the\n" +
			"server validates the config, installs the forge webhook, ensures the\n" +
			"loop/* labels exist and verifies bot write access, rolling the row back\n" +
			"on any onboarding failure.\n\n" +
			"Mint a token with the `act` scope via POST /api/v1/tokens first; pass it\n" +
			"with --token or $AGENTLOOP_TOKEN. See docs/api.md.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRepoAdd(cmd.Context(), cmd.OutOrStdout(), args[0], opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.server, "server", os.Getenv(envRepoServer),
		"base URL of the daemon, e.g. https://agentloop.example.com; default: $"+envRepoServer)
	f.StringVar(&opts.token, "token", os.Getenv(envRepoToken),
		"bearer token with the `act` scope; default: $"+envRepoToken)
	f.StringVar(&opts.repoURL, "repo-url", "",
		"forge HTML root, e.g. https://github.com/<owner>/<repo> (required)")
	f.StringArrayVar(&opts.usernames, "username", nil,
		"allowlisted issue author; repeat for more than one (at least one required)")
	f.StringArrayVar(&opts.botUsernames, "bot-username", nil,
		"trusted automation account, e.g. github-actions[bot]; repeatable")
	f.StringVar(&opts.mentionBot, "mention-bot", "",
		"forge login the loop's PAT authenticates as (answers @<login> mentions)")
	f.StringArrayVar(&opts.exclusionLabel, "exclusion-label", nil,
		"issues carrying this label are skipped by every prompt; repeatable")
	f.StringVar(&opts.workerImage, "worker-image", "",
		"override the per-issue worker image; empty uses the cluster default")
	f.BoolVar(&opts.devcontainer, "devcontainer", false,
		"build the worker from the repo's .devcontainer instead of a fixed image")
	f.StringVar(&opts.webhookSecret, "webhook-secret", "",
		"per-repo webhook secret (>=16 chars); empty uses the daemon-wide default")
	f.StringVar(&opts.acpxConfigFile, "acpx-config-file", "",
		"path to the repo's acpx-config YAML; empty seeds the built-in default")
	f.BoolVar(&opts.noSeedPrompts, "no-seed-prompts", false,
		"do not seed the built-in plan/code prompts (advanced; row is unusable until prompts are added)")
	return cmd
}

// runRepoAdd validates the connection flags, builds the request body and posts
// it, printing the created repo on success.
func runRepoAdd(ctx context.Context, out io.Writer, name string, opts repoAddOptions) error {
	if strings.TrimSpace(opts.server) == "" {
		return fmt.Errorf("--server is required (or set $%s)", envRepoServer)
	}
	if strings.TrimSpace(opts.token) == "" {
		return fmt.Errorf("--token is required (or set $%s); mint one via POST /api/v1/tokens with the `act` scope", envRepoToken)
	}
	body, err := buildRepoCreate(name, opts)
	if err != nil {
		return err
	}
	created, err := postRepoCreate(ctx, http.DefaultClient, opts.server, opts.token, body)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "created repo %q (%s)\n", created.Name, created.Identity.RepoURL)
	return nil
}

// buildRepoCreate assembles the apiv1.RepoCreate body from the parsed flags,
// rejecting the two inputs the server also requires (repoURL, at least one
// username) up front so a typo is caught before the network round-trip. Every
// other default (rate limit, alert windows, acpx-config) is filled server-side
// by buildNewRepo, so the CLI mirrors the Web UI's minimal-form behaviour.
func buildRepoCreate(name string, opts repoAddOptions) (apiv1.RepoCreate, error) {
	if strings.TrimSpace(name) == "" {
		return apiv1.RepoCreate{}, errors.New("repo name is required")
	}
	if strings.TrimSpace(opts.repoURL) == "" {
		return apiv1.RepoCreate{}, errors.New("--repo-url is required")
	}
	if len(opts.usernames) == 0 {
		return apiv1.RepoCreate{}, errors.New("at least one --username is required")
	}
	body := apiv1.RepoCreate{
		Name: name,
		Identity: apiv1.RepoIdentity{
			RepoURL:         opts.repoURL,
			Usernames:       opts.usernames,
			BotUsernames:    opts.botUsernames,
			BotUsername:     opts.mentionBot,
			ExclusionLabels: opts.exclusionLabel,
		},
		Infra: apiv1.RepoInfra{
			WorkerImage:  opts.workerImage,
			Devcontainer: opts.devcontainer,
		},
	}
	if opts.webhookSecret != "" {
		s := opts.webhookSecret
		body.WebhookSecret = &s
	}
	if opts.acpxConfigFile != "" {
		raw, err := os.ReadFile(opts.acpxConfigFile)
		if err != nil {
			return apiv1.RepoCreate{}, fmt.Errorf("read --acpx-config-file: %w", err)
		}
		s := string(raw)
		body.AcpxConfig = &s
	}
	if opts.noSeedPrompts {
		seed := false
		body.SeedDefaultPrompts = &seed
	}
	return body, nil
}

// postRepoCreate performs the authenticated POST /api/v1/repos and maps the
// response to either the created view or a CLI error. A structured JSON error
// body ({"error","code"}) is surfaced verbatim so the operator sees the exact
// server-side reason (duplicate name, onboarding step that failed, missing
// config-db); a non-JSON body falls back to the status line plus the raw text.
func postRepoCreate(ctx context.Context, client *http.Client, server, token string, body apiv1.RepoCreate) (*apiv1.RepoConfigView, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request body: %w", err)
	}
	endpoint := strings.TrimRight(server, "/") + "/api/v1/repos"
	ctx, cancel := context.WithTimeout(ctx, repoAPITimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusCreated {
		var view apiv1.RepoConfigView
		if err := json.Unmarshal(respBody, &view); err != nil {
			return nil, fmt.Errorf("decode 201 response: %w", err)
		}
		return &view, nil
	}
	return nil, repoAPIError(resp.StatusCode, respBody)
}

// repoAPIError turns a non-201 response into a CLI error. It prefers the
// spec's structured Error body so the message is the server's own wording;
// only when that cannot be parsed does it fall back to the status + raw bytes.
func repoAPIError(status int, respBody []byte) error {
	var apiErr apiv1.Error
	if err := json.Unmarshal(respBody, &apiErr); err == nil && apiErr.Error != "" {
		return fmt.Errorf("server rejected the request (HTTP %d): %s", status, apiErr.Error)
	}
	msg := strings.TrimSpace(string(respBody))
	if msg == "" {
		return fmt.Errorf("server rejected the request (HTTP %d)", status)
	}
	return fmt.Errorf("server rejected the request (HTTP %d): %s", status, msg)
}
