package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// ListRepoPrompts returns every prompt held by a repo, sorted by name.
func (h *apiHandler) ListRepoPrompts(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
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
	out := make([]apiv1.PromptView, 0, len(repo.Prompts))
	for _, p := range repo.Prompts {
		out = append(out, toAPIPromptView(p, repo.Builtin[p.Name]))
	}
	writeJSON(w, http.StatusOK, out)
}

// GetRepoPrompt reads one prompt's editable state.
func (h *apiHandler) GetRepoPrompt(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, promptName apiv1.PromptName) {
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
	p := findPrompt(repo, promptName)
	if p == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("prompt %q not found in repo %q", promptName, name))
		return
	}
	writeJSON(w, http.StatusOK, toAPIPromptView(p, repo.Builtin[p.Name]))
}

// UpdateRepoPrompt creates or replaces one prompt in a repo. The write always
// marks the resulting prompt as a user override (builtin=false) so a later
// DELETE can distinguish it from the shipped defaults.
func (h *apiHandler) UpdateRepoPrompt(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, promptName apiv1.PromptName) {
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return
	}
	var body apiv1.PromptUpdate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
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
	if p := findPrompt(repo, promptName); p != nil {
		applyPromptUpdate(p, promptName, body)
	} else {
		newP := &config.Prompt{Name: promptName}
		applyPromptUpdate(newP, promptName, body)
		repo.Prompts = append(repo.Prompts, newP)
	}
	// PUT always overrides the built-in flag: the caller supplied a body, so
	// this is by definition a user override. A follow-up DELETE on a built-in
	// name re-loads the embedded default and flips the flag back.
	delete(repo.Builtin, promptName)

	if err := h.s.cfg.ConfigDB.UpsertRepo(ctx, repo); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := reloadPrompt(ctx, h.s.cfg.ConfigDB, name, promptName)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// DeleteRepoPrompt removes a prompt row. For a built-in name (plan/code) the
// row is replaced with the embedded default and marked builtin=true — the
// "reset to built-in" semantics from issue #685. For a custom name the row is
// removed and the response is 204.
func (h *apiHandler) DeleteRepoPrompt(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, promptName apiv1.PromptName) {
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
	idx := findPromptIndex(repo, promptName)
	if idx < 0 {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("prompt %q not found in repo %q", promptName, name))
		return
	}

	if isBuiltinName(promptName) {
		builtin, err := config.LoadDefaultPrompt(promptName)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		repo.Prompts[idx] = builtin
		if repo.Builtin == nil {
			repo.Builtin = map[string]bool{}
		}
		repo.Builtin[promptName] = true
		if err := h.s.cfg.ConfigDB.UpsertRepo(ctx, repo); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		updated, err := reloadPrompt(ctx, h.s.cfg.ConfigDB, name, promptName)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
		return
	}

	repo.Prompts = append(repo.Prompts[:idx], repo.Prompts[idx+1:]...)
	delete(repo.Builtin, promptName)
	if err := h.s.cfg.ConfigDB.UpsertRepo(ctx, repo); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// reloadPrompt reads the repo back from the store and returns the named
// prompt as a fresh view — the round trip proves the write is visible to any
// reader (the point of #684's "no reload dance").
func reloadPrompt(ctx context.Context, store *configdb.Store, repoName, promptName string) (apiv1.PromptView, error) {
	repo, err := store.LoadOne(ctx, repoName)
	if err != nil {
		return apiv1.PromptView{}, err
	}
	p := findPrompt(repo, promptName)
	if p == nil {
		return apiv1.PromptView{}, fmt.Errorf("prompt %q vanished after write to repo %q", promptName, repoName)
	}
	return toAPIPromptView(p, repo.Builtin[p.Name]), nil
}

func findPrompt(r *config.Repo, name string) *config.Prompt {
	for _, p := range r.Prompts {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func findPromptIndex(r *config.Repo, name string) int {
	for i, p := range r.Prompts {
		if p.Name == name {
			return i
		}
	}
	return -1
}

func isBuiltinName(name string) bool {
	for _, n := range config.DefaultNames {
		if n == name {
			return true
		}
	}
	return false
}

// applyPromptUpdate copies the writable fields from an API PromptUpdate onto
// a *config.Prompt. Name and Path are set from the URL / a "webui" marker so
// LoadOne can attribute the row without a source file.
func applyPromptUpdate(p *config.Prompt, name string, body apiv1.PromptUpdate) {
	p.Name = name
	if p.Path == "" {
		p.Path = "<webui>/" + name + ".md"
	}
	p.InputLabel = body.InputLabel
	p.InProcessLabel = body.InProcessLabel
	p.OutputLabel = body.OutputLabel
	p.QuestionsLabel = body.QuestionsLabel
	p.OpenOnly = body.OpenOnly
	p.Concurrency = int(body.Concurrency)
	p.Timeout = time.Duration(body.TimeoutSeconds) * time.Second
	p.MaxRestarts = int(body.MaxRestarts)
	p.MaxInfraRetries = int(body.MaxInfraRetries)
	p.MaxTimeouts = int(body.MaxTimeouts)
	p.CIGateLabel = body.CiGateLabel
	p.MaxCIFixes = int(body.MaxCIFixes)
	p.CIPendingTimeout = time.Duration(body.CiPendingTimeoutSeconds) * time.Second
	p.MaxIssueUpdates = int(body.MaxIssueUpdates)
	p.MaxPRFeedback = int(body.MaxPRFeedback)
	p.CIPassLabel = body.CiPassLabel
	p.AutoMergeLabel = body.AutoMergeLabel
	p.WaitingForReviewLabel = body.WaitingForReviewLabel
	p.MergeMethod = string(body.MergeMethod)
	p.MaxConflictFixes = int(body.MaxConflictFixes)
	p.MergeFixConcurrency = int(body.MergeFixConcurrency)
	p.MaxUnknownMergeabilityPolls = int(body.MaxUnknownMergeabilityPolls)
	p.UpdateIssueBody = body.UpdateIssueBody
	p.PendingInfraTimeout = time.Duration(body.PendingInfraTimeoutSeconds) * time.Second
	p.MaxOOMRetries = int(body.MaxOOMRetries)
	p.ParkingLabels = cloneNonEmpty(body.ParkingLabels)
	p.ReportIssue = body.ReportIssue
	p.ReviewsPR = body.ReviewsPR
	p.MaxReviewCycles = int(body.MaxReviewCycles)
	p.Tool = body.Tool
	p.Routes = cloneStringMap(body.Routes)
	p.Body = body.Body
}

func toAPIPromptView(p *config.Prompt, builtin bool) apiv1.PromptView {
	return apiv1.PromptView{
		Name:                        p.Name,
		Path:                        p.Path,
		InputLabel:                  p.InputLabel,
		InProcessLabel:              p.InProcessLabel,
		OutputLabel:                 p.OutputLabel,
		QuestionsLabel:              p.QuestionsLabel,
		OpenOnly:                    p.OpenOnly,
		Concurrency:                 int32(p.Concurrency),
		TimeoutSeconds:              int64(p.Timeout / time.Second),
		MaxRestarts:                 int32(p.MaxRestarts),
		MaxInfraRetries:             int32(p.MaxInfraRetries),
		MaxTimeouts:                 int32(p.MaxTimeouts),
		CiGateLabel:                 p.CIGateLabel,
		MaxCIFixes:                  int32(p.MaxCIFixes),
		CiPendingTimeoutSeconds:     int64(p.CIPendingTimeout / time.Second),
		MaxIssueUpdates:             int32(p.MaxIssueUpdates),
		MaxPRFeedback:               int32(p.MaxPRFeedback),
		CiPassLabel:                 p.CIPassLabel,
		AutoMergeLabel:              p.AutoMergeLabel,
		WaitingForReviewLabel:       p.WaitingForReviewLabel,
		MergeMethod:                 apiv1.PromptViewMergeMethod(p.MergeMethod),
		MaxConflictFixes:            int32(p.MaxConflictFixes),
		MergeFixConcurrency:         int32(p.MergeFixConcurrency),
		MaxUnknownMergeabilityPolls: int32(p.MaxUnknownMergeabilityPolls),
		UpdateIssueBody:             p.UpdateIssueBody,
		PendingInfraTimeoutSeconds:  int64(p.PendingInfraTimeout / time.Second),
		MaxOOMRetries:               int32(p.MaxOOMRetries),
		ParkingLabels:               stringSliceOrEmpty(p.ParkingLabels),
		ReportIssue:                 p.ReportIssue,
		ReviewsPR:                   p.ReviewsPR,
		MaxReviewCycles:             int32(p.MaxReviewCycles),
		Tool:                        p.Tool,
		Routes:                      stringMapOrEmpty(p.Routes),
		Body:                        p.Body,
		Builtin:                     builtin,
	}
}

// cloneStringMap returns a copy of m with the nil-vs-empty distinction erased
// so a round-trip Update -> GET yields the same shape the SPA sent.
func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// stringMapOrEmpty guarantees the marshalled JSON emits {} instead of null,
// matching the required-fields contract in the OpenAPI schema.
func stringMapOrEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
