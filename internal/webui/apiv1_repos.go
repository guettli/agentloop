package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// errCodeConfigDBNotConfigured is the machine-readable code returned with an
// HTTP 503 whenever a /api/v1/repos endpoint is hit on a server whose Config
// has no ConfigDB store (e.g. a `serve` command started without
// --config-db). The SPA branches on it to hide the edit forms entirely
// rather than presenting them as broken.
const errCodeConfigDBNotConfigured = "config-db-not-configured"

// ListRepos returns every repo held by the config store, sorted by name.
// Returns 503 when the daemon has no --config-db wired.
func (h *apiHandler) ListRepos(w http.ResponseWriter, r *http.Request) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	repos, err := h.s.cfg.ConfigDB.LoadAll(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.RepoConfigView, 0, len(repos))
	for _, repo := range repos {
		out = append(out, toAPIRepoConfigView(repo, h.webhookStatusFn()))
	}
	writeJSON(w, http.StatusOK, out)
}

// ListKnownUsernames returns the union of `identity.usernames` +
// `identity.botUsernames` across every configured repo that shares the same
// forge base (host) as the caller-supplied `repoURL`. Powers the Add-repo
// username checklist: a preselectable set of forge users the operator has
// already vetted, so a typo in the free-form field does not silently mint an
// attacker-controllable allowlist entry (issue #885).
func (h *apiHandler) ListKnownUsernames(w http.ResponseWriter, r *http.Request, params apiv1.ListKnownUsernamesParams) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	base, err := forgeBaseFromURL(params.RepoURL)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	repos, err := h.s.cfg.ConfigDB.LoadAll(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	humans, bots := collectKnownUsernames(repos, base)
	writeJSON(w, http.StatusOK, apiv1.KnownUsernamesView{
		ForgeBase:    base,
		Usernames:    humans,
		BotUsernames: bots,
	})
}

// forgeBaseFromURL extracts the host (+ optional port) from a forge URL and
// lower-cases it so hosts differing only in case group together. Refuses
// inputs without a host — a bare path like "owner/repo" cannot be matched
// against another repo's forge base without guessing the scheme.
func forgeBaseFromURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("repoURL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("repoURL %q: %w", raw, err)
	}
	host := u.Host
	if host == "" {
		return "", fmt.Errorf("repoURL %q has no host", raw)
	}
	return strings.ToLower(host), nil
}

// collectKnownUsernames walks every repo and, for those whose repoURL resolves
// to the same forge base, folds `Usernames` and `BotUsernames` into two sorted
// de-duplicated slices. Repos whose repoURL fails to parse or does not name a
// host are quietly skipped — a bad row must not break the picker for the
// good ones.
func collectKnownUsernames(repos []*config.Repo, base string) (humans, bots []string) {
	humanSet := map[string]struct{}{}
	botSet := map[string]struct{}{}
	for _, r := range repos {
		if r == nil || r.Config == nil {
			continue
		}
		rb, err := forgeBaseFromURL(r.Config.RepoURL)
		if err != nil || rb != base {
			continue
		}
		for _, name := range r.Config.Usernames {
			if name = strings.TrimSpace(name); name != "" {
				humanSet[name] = struct{}{}
			}
		}
		for _, name := range r.Config.BotUsernames {
			if name = strings.TrimSpace(name); name != "" {
				botSet[name] = struct{}{}
			}
		}
	}
	return sortedKeys(humanSet), sortedKeys(botSet)
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CreateRepo persists a new repo row from the body and, if the server has a
// RepoOnboarder attached, runs it to install the webhook, ensure the loop/*
// labels exist and verify write access. A duplicate name is a 409; a validation
// failure is a 400; an onboarding failure rolls the row back and returns a 502
// naming the failing step so the operator never lands on a half-configured repo.
func (h *apiHandler) CreateRepo(w http.ResponseWriter, r *http.Request) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	var body apiv1.RepoCreate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if body.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "name is required")
		return
	}
	repo, err := buildNewRepo(body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	if err := h.s.cfg.ConfigDB.CreateRepo(ctx, repo); err != nil {
		if errors.Is(err, configdb.ErrAlreadyExists) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		// CreateRepo runs Config/Prompt/Repo.Validate before writing, so a
		// bad input is a 400. Anything else is a genuine 500.
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.s.cfg.RepoOnboarder != nil {
		// Hand the acting user's PAT to the onboarder so it can promote the
		// bot to a collaborator on a repo the operator just created (issue
		// #883). A missing forge identity, an unreadable one, or an unset
		// AGENTLOOP_TOKEN_ENC_KEY yields the empty string — the onboarder
		// then skips the invite step and surfaces the same "bot lacks write
		// access" error it did before.
		userToken := h.userForgeToken(r)
		if err := h.s.cfg.RepoOnboarder(ctx, repo, userToken); err != nil {
			// Roll back so a retry from the UI starts clean. DeleteRepo is
			// idempotent; ignoring its error is fine — a stuck row would
			// surface as a 409 on the next attempt, which the operator can
			// resolve by clicking through the existing edit surface.
			_ = h.s.cfg.ConfigDB.DeleteRepo(ctx, repo.Name)
			writeJSONError(w, http.StatusBadGateway, "onboarding failed: "+err.Error())
			return
		}
	}
	// Re-read to normalise duration truncation / builtin-flag rehydration
	// the same way the edit endpoints do.
	created, err := h.s.cfg.ConfigDB.LoadOne(ctx, repo.Name)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, toAPIRepoConfigView(created, h.webhookStatusFn()))
}

// buildNewRepo turns the API body into a *config.Repo ready for CreateRepo.
// Applies the same defaults the file loader would (so the operator does not
// have to pass every field) and seeds the built-in plan/code prompts unless
// the caller opted out via seedDefaultPrompts=false.
func buildNewRepo(body apiv1.RepoCreate) (*config.Repo, error) {
	seed := true
	if body.SeedDefaultPrompts != nil {
		seed = *body.SeedDefaultPrompts
	}
	webhookSecret := ""
	if body.WebhookSecret != nil {
		webhookSecret = *body.WebhookSecret
	}
	cfg := &config.Config{
		RepoURL:              body.Identity.RepoURL,
		Usernames:            cloneNonEmpty(body.Identity.Usernames),
		BotUsernames:         cloneNonEmpty(body.Identity.BotUsernames),
		BotUsername:          body.Identity.BotUsername,
		ExclusionLabels:      cloneNonEmpty(body.Identity.ExclusionLabels),
		RateLimitWindow:      config.DefaultRateLimitWindow,
		RateLimitMax:         config.DefaultRateLimitMax,
		DefaultPrompts:       seed,
		SupervisorNotifyURLs: cloneNonEmpty(body.Alerts.SupervisorNotifyURLs),
		IdleAlertWindow:      time.Duration(body.Alerts.IdleAlertWindowSeconds) * time.Second,
		StuckAlertWindow:     time.Duration(body.Alerts.StuckAlertWindowSeconds) * time.Second,
		WebhookSecret:        webhookSecret,
		WorkerImage:          body.Infra.WorkerImage,
		Devcontainer:         body.Infra.Devcontainer,
	}
	cfg.ApplyDefaults()
	// A repo whose acpx-config is empty is rejected on every tick (see
	// scheduler.runLoopForRepo), so the UI onboarding flow must carry one.
	// Fall back to the built-in default when the caller omits it, then parse
	// it through the same agent.ParseConfig the tick uses so a malformed value
	// fails here as a 400 instead of silently in the loop (issue #969).
	acpxYAML := config.DefaultAcpxConfigYAML
	if body.AcpxConfig != nil && strings.TrimSpace(*body.AcpxConfig) != "" {
		acpxYAML = *body.AcpxConfig
	}
	if _, err := agent.ParseConfig([]byte(acpxYAML)); err != nil {
		return nil, fmt.Errorf("acpxConfig: %w", err)
	}
	repo := &config.Repo{
		Name:           body.Name,
		Config:         cfg,
		Builtin:        map[string]bool{},
		AcpxConfigYAML: acpxYAML,
	}
	if seed {
		for _, name := range config.DefaultNames {
			p, err := config.LoadDefaultPrompt(name)
			if err != nil {
				return nil, fmt.Errorf("seed default prompt %q: %w", name, err)
			}
			repo.Prompts = append(repo.Prompts, p)
			repo.Builtin[name] = true
		}
	}
	return repo, nil
}

// GetRepo returns one repo's editable config.
func (h *apiHandler) GetRepo(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	repo, err := h.s.cfg.ConfigDB.LoadOne(r.Context(), name)
	if errors.Is(err, configdb.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPIRepoConfigView(repo, h.webhookStatusFn()))
}

// DeleteRepo removes a repo row via configdb.Store.DeleteRepo, which cascades
// to every side row (prompts, labels, routes). The tick engine stops
// processing the repo on the next tick; the loop's mirror/runtime data on the
// PV is left in place as a harmless orphan (a separate prune can reclaim it).
//
// When a RepoOffboarder is wired, it is invoked best-effort AFTER the row is
// gone so the forge stops delivering to /webhooks/{repo}. A webhook-cleanup
// failure is logged and swallowed — an operator whose forge token was already
// revoked must still be able to decommission the repo.
func (h *apiHandler) DeleteRepo(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	ctx := r.Context()
	// configdb.Store.DeleteRepo is idempotent (deleting a missing name is
	// a no-op), so load-first to translate the missing case into 404 for the
	// caller rather than silently returning 204 on a typo.
	repo, err := h.s.cfg.ConfigDB.LoadOne(ctx, name)
	if errors.Is(err, configdb.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := h.s.cfg.ConfigDB.DeleteRepo(ctx, name); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if h.s.cfg.RepoOffboarder != nil {
		if err := h.s.cfg.RepoOffboarder(ctx, repo); err != nil {
			slog.ErrorContext(ctx, "repo deleted but webhook cleanup failed", "component", "webui", "repo", name, "err", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// UpdateRepoIdentity replaces the identity section — repoURL, human/bot
// allowlists, mention-answer bot login and exclusion labels. The whole
// section is overwritten (no per-field merge) so the client submits the same
// shape it read via GetRepo.
func (h *apiHandler) UpdateRepoIdentity(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	h.patchRepo(w, r, name, func(cfg *config.Config) error {
		var body apiv1.RepoIdentityUpdate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return fmt.Errorf("invalid JSON body: %w", err)
		}
		cfg.RepoURL = body.RepoURL
		cfg.Usernames = cloneNonEmpty(body.Usernames)
		cfg.BotUsernames = cloneNonEmpty(body.BotUsernames)
		cfg.BotUsername = body.BotUsername
		cfg.ExclusionLabels = cloneNonEmpty(body.ExclusionLabels)
		return nil
	})
}

// UpdateRepoAlerts replaces the idle/stuck-alert windows and the notify URLs.
// Durations arrive in whole seconds so the TS client stays plain numbers.
func (h *apiHandler) UpdateRepoAlerts(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	h.patchRepo(w, r, name, func(cfg *config.Config) error {
		var body apiv1.RepoAlertsUpdate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return fmt.Errorf("invalid JSON body: %w", err)
		}
		cfg.IdleAlertWindow = time.Duration(body.IdleAlertWindowSeconds) * time.Second
		cfg.StuckAlertWindow = time.Duration(body.StuckAlertWindowSeconds) * time.Second
		cfg.SupervisorNotifyURLs = cloneNonEmpty(body.SupervisorNotifyURLs)
		return nil
	})
}

// UpdateRepoInfra replaces the worker image and devcontainer toggle.
func (h *apiHandler) UpdateRepoInfra(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	h.patchRepo(w, r, name, func(cfg *config.Config) error {
		var body apiv1.RepoInfraUpdate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return fmt.Errorf("invalid JSON body: %w", err)
		}
		cfg.WorkerImage = body.WorkerImage
		cfg.Devcontainer = body.Devcontainer
		// Optional in the PATCH body: nil leaves the current probes unchanged,
		// an explicit (possibly empty) array replaces them.
		if body.PreflightCommands != nil {
			cfg.PreflightCommands = cloneNonEmpty(*body.PreflightCommands)
		}
		return nil
	})
}

// UpdateRepoWebhook replaces the per-repo webhookSecret. Empty disables
// webhook receipt for this repo; a non-empty value must clear
// Config.validate's 16-character minimum, or UpsertRepo rejects the write.
func (h *apiHandler) UpdateRepoWebhook(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	h.patchRepo(w, r, name, func(cfg *config.Config) error {
		var body apiv1.RepoWebhookUpdate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return fmt.Errorf("invalid JSON body: %w", err)
		}
		cfg.WebhookSecret = body.WebhookSecret
		return nil
	})
}

// GetRepoAcpxConfig returns the repo's acpx-config YAML so the Web UI can edit
// it in place. It is a separate endpoint from GetRepo, gated on the write
// scope, because an acpx-config can carry an env: map: anyone who may read it
// can already rewrite it, and a read-scoped token gets the rest of the repo
// config without it.
func (h *apiHandler) GetRepoAcpxConfig(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	repo, err := h.s.cfg.ConfigDB.LoadOne(r.Context(), name)
	if errors.Is(err, configdb.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, apiv1.RepoAcpxConfigView{AcpxConfig: repo.AcpxConfigYAML})
}

// UpdateRepoAcpxConfig replaces the repo's acpx-config YAML — the agent, its
// flags and the tools: list a prompt's tool: selects from. It is the only way
// to change it after the repo was created, which is what a per-prompt tool
// needs: a reviewer that runs on a different agent than the coder has to be
// declared in tools: first (issue #1373).
//
// The YAML is parsed here so a typo is a 400 with the parse error rather than
// a repo the tick engine silently refuses later; UpsertRepo then re-validates
// the whole repo, so dropping a tool a prompt still names is rejected too.
func (h *apiHandler) UpdateRepoAcpxConfig(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	h.patchRepoFull(w, r, name, func(repo *config.Repo) error {
		var body apiv1.RepoAcpxConfigUpdate
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return fmt.Errorf("invalid JSON body: %w", err)
		}
		if strings.TrimSpace(body.AcpxConfig) == "" {
			return fmt.Errorf("acpxConfig must not be empty: a repo without one is rejected by the tick engine")
		}
		if _, err := agent.ParseConfig([]byte(body.AcpxConfig)); err != nil {
			return fmt.Errorf("acpxConfig is not a valid acpx-config: %w", err)
		}
		repo.AcpxConfigYAML = body.AcpxConfig
		return nil
	})
}

// patchRepo is the shared plumbing for every UpdateRepo* endpoint: it loads
// the repo, hands its Config to the section-specific mutator, then persists
// the whole repo via UpsertRepo so the section rewrite is atomic. LoadOne
// followed by UpsertRepo is safe here because the configdb.Store serialises
// writes on a single connection (see internal/configdb.Open) — no
// interleaving reader can observe a half-migrated repo.
func (h *apiHandler) patchRepo(w http.ResponseWriter, r *http.Request, name string, mutate func(*config.Config) error) {
	h.patchRepoFull(w, r, name, func(repo *config.Repo) error { return mutate(repo.Config) })
}

// patchRepoFull is patchRepo for a section that lives on the Repo rather than
// on its Config (today: the acpx-config YAML).
func (h *apiHandler) patchRepoFull(w http.ResponseWriter, r *http.Request, name string, mutate func(*config.Repo) error) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	ctx := r.Context()
	repo, err := h.s.cfg.ConfigDB.LoadOne(ctx, name)
	if errors.Is(err, configdb.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := mutate(repo); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.s.cfg.ConfigDB.UpsertRepo(ctx, repo); err != nil {
		// UpsertRepo runs Config.Validate + Repo.Validate before writing, so
		// any bad user input surfaces here as a 400 rather than a 500.
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := h.s.cfg.ConfigDB.LoadOne(ctx, name)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toAPIRepoConfigView(updated, h.webhookStatusFn()))
}

// userForgeToken returns the acting caller's decrypted forge PAT, or "" when
// no identity is connected / the token cannot be decrypted / no encryption key
// is configured. Errors are intentionally silent: this is a best-effort hint
// for CreateRepo to use during onboarding, not a required input — the failure
// mode is "onboarder skips the invite step" rather than "request fails".
func (h *apiHandler) userForgeToken(r *http.Request) string {
	if len(h.s.cfg.TokenEncKey) == 0 {
		return ""
	}
	username, ok := h.authenticatedUser(r)
	if !ok {
		return ""
	}
	fi, ok, err := h.s.cfg.Store.GetForgeIdentity(username)
	if err != nil || !ok {
		return ""
	}
	token, err := store.DecryptToken(h.s.cfg.TokenEncKey, fi.TokenEnc)
	if err != nil {
		return ""
	}
	return token
}

func writeConfigDBUnavailable(w http.ResponseWriter) {
	writeJSONErrorCode(w, http.StatusServiceUnavailable,
		"repo config store is not configured on this server (start the daemon with --config-db)",
		errCodeConfigDBNotConfigured)
}

// cloneNonEmpty returns a copy of s stripped of the nil-slice/empty-slice
// distinction that survives JSON round-tripping. Storing []string(nil) and
// []string{} produce the same rows on disk, but the round-trip test compares
// slice equality — normalising here keeps future test coverage stable.
func cloneNonEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

// toAPIRepoConfigView renders a repo row for the /api/v1/repos read side.
// webhookStatus is the daemon's live webhook-status lookup (Data.WebhookStatus,
// backed by mirrorRegistry.webhookStatusFor); pass nil in the read-only `serve`
// command, where the signal cannot be observed — the view then reports the
// webhook as active, matching LoopView.WebhookConfigured's default so the SPA
// does not warn on a signal it cannot see (issue #713).
func toAPIRepoConfigView(r *config.Repo, webhookStatus func(loop string) (bool, string)) apiv1.RepoConfigView {
	cfg := r.Config
	// Live wiring/delivery state, distinct from the per-repo secret override.
	webhookActive := true
	var webhookReason string
	if webhookStatus != nil {
		webhookActive, webhookReason = webhookStatus(r.Name)
	}
	return apiv1.RepoConfigView{
		Name: r.Name,
		Identity: apiv1.RepoIdentity{
			RepoURL:         cfg.RepoURL,
			Usernames:       stringSliceOrEmpty(cfg.Usernames),
			BotUsernames:    stringSliceOrEmpty(cfg.BotUsernames),
			BotUsername:     cfg.BotUsername,
			ExclusionLabels: stringSliceOrEmpty(cfg.ExclusionLabels),
		},
		Alerts: apiv1.RepoAlerts{
			IdleAlertWindowSeconds:  int64(cfg.IdleAlertWindow / time.Second),
			StuckAlertWindowSeconds: int64(cfg.StuckAlertWindow / time.Second),
			SupervisorNotifyURLs:    stringSliceOrEmpty(cfg.SupervisorNotifyURLs),
		},
		Infra: apiv1.RepoInfra{
			WorkerImage:       cfg.WorkerImage,
			Devcontainer:      cfg.Devcontainer,
			PreflightCommands: ptrStringSlice(stringSliceOrEmpty(cfg.PreflightCommands)),
		},
		Webhook: apiv1.RepoWebhookView{
			WebhookSecretSet: cfg.WebhookSecret != "",
			WebhookActive:    webhookActive,
			WebhookReason:    strPtrOrNil(webhookReason),
		},
	}
}

// webhookStatusFn returns the daemon's live webhook-status lookup, or nil when
// no Data source is wired (e.g. a directly-constructed handler in tests, or the
// read-only serve command). toAPIRepoConfigView treats nil as "active".
func (h *apiHandler) webhookStatusFn() func(loop string) (bool, string) {
	if h.s.cfg.Data == nil {
		return nil
	}
	return h.s.cfg.Data.WebhookStatus
}

// strPtrOrNil returns nil for the empty string so an optional string field is
// omitted from the JSON rather than emitted as "".
func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ptrStringSlice returns a pointer to s, for an optional array field in a
// generated request/response struct (nil would omit it; we always surface the
// list, empty included, on the read side).
func ptrStringSlice(s []string) *[]string { return &s }

// stringSliceOrEmpty guarantees the marshalled JSON emits [] instead of null,
// matching the required-fields contract in the OpenAPI schema (which forbids
// null via additionalProperties: false + omitting nullable).
func stringSliceOrEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
