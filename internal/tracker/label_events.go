package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	forges "github.com/git-pkgs/forge"
)

// LabelEvent records one labeled/unlabeled action on an issue, with the time
// the forge recorded it. resolveMultiLoop uses this timeline to decide
// whether an OutputLabel left on a multi-labelled issue is truly stale (the
// live label was set after it) or a freshly-applied marker that must be
// preserved.
type LabelEvent struct {
	// Name is the label that was added or removed.
	Name string
	// Action is LabelActionLabeled or LabelActionUnlabeled.
	Action string
	// CreatedAt is when the forge recorded the event.
	CreatedAt time.Time
}

// LabelEvent action values.
const (
	LabelActionLabeled   = "labeled"
	LabelActionUnlabeled = "unlabeled"
)

// ErrLabelTimingUnsupported is returned by Tracker.ListIssueLabelEvents when
// the bound forge does not expose per-label timestamps. Callers must treat
// this as "ordering information is unavailable" and fall back to a safe
// default rather than treating it as a hard error.
var ErrLabelTimingUnsupported = errors.New("tracker: label-event timeline not supported by this forge")

// ListIssueLabelEvents returns the chronological list of labeled/unlabeled
// events for the issue. On forges that do not expose per-label timestamps it
// returns ErrLabelTimingUnsupported with a nil slice.
//
// Currently only GitHub (and GitHub Enterprise) is supported: the GitHub
// timeline event API is the only one we already consume. Gitea/Forgejo and
// GitLab return ErrLabelTimingUnsupported so callers can decide a forge-wide
// fallback (today: keep the existing drop-stale-OutputLabels behaviour in
// resolveMultiLoop).
func (c *Client) ListIssueLabelEvents(ctx context.Context, number int) ([]LabelEvent, error) {
	if c.forgeType != forges.GitHub {
		return nil, ErrLabelTimingUnsupported
	}
	return c.listGitHubLabelEvents(ctx, number)
}

// listGitHubLabelEvents walks /repos/{owner}/{repo}/issues/{n}/events,
// filters to labeled/unlabeled entries and returns them in the order GitHub
// returned them (oldest-first). It paginates until the API stops returning a
// Link: rel="next" so issues with very busy label histories are still covered.
func (c *Client) listGitHubLabelEvents(ctx context.Context, number int) ([]LabelEvent, error) {
	base := c.apiBase
	if base == "" {
		base = "https://api.github.com"
		if c.domain != "github.com" {
			base = "https://" + c.domain + "/api/v3"
		}
	}
	page := 1
	var out []LabelEvent
	for {
		u := fmt.Sprintf("%s/repos/%s/%s/issues/%d/events?per_page=100&page=%d",
			base, url.PathEscape(c.owner), url.PathEscape(c.repo), number, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, fmt.Errorf("build issue events request: %w", err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("list issue events: %w", err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read issue events response: %w", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("list issue events: HTTP %d: %s", resp.StatusCode, string(body))
		}
		var entries []struct {
			Event     string    `json:"event"`
			CreatedAt time.Time `json:"created_at"`
			Label     struct {
				Name string `json:"name"`
			} `json:"label"`
		}
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, fmt.Errorf("decode issue events: %w", err)
		}
		for _, e := range entries {
			if e.Event != LabelActionLabeled && e.Event != LabelActionUnlabeled {
				continue
			}
			if e.Label.Name == "" {
				continue
			}
			out = append(out, LabelEvent{
				Name:      e.Label.Name,
				Action:    e.Event,
				CreatedAt: e.CreatedAt,
			})
		}
		if !hasNextLink(resp.Header.Get("Link")) {
			break
		}
		page++
	}
	return out, nil
}

// hasNextLink reports whether a GitHub Link header advertises a next page.
// The header looks like:
//
//	<https://api.github.com/...?page=2>; rel="next", <...>; rel="last"
//
// A substring check on rel="next" is sufficient: if the marker is present
// then by GitHub's contract another page exists.
func hasNextLink(h string) bool {
	return strings.Contains(h, `rel="next"`)
}
