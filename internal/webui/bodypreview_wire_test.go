package webui

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestListPayloadCarriesPreviewNotBody is the end-to-end guard the first
// version of #1452 was missing. Every other test covered either the reduction
// function (in forgemirror) or the data layer; nothing asserted that the
// preview actually reaches the wire. Mutating `v.BodyPreview = row.BodyPreview`
// in readIssue to a discard left the whole suite green while every loop-view
// row rendered blank in production -- the one user-visible thing the change
// exists to deliver.
//
// It pins both halves of the contract: the list response carries bodyPreview
// and does NOT carry the body.
func TestListPayloadCarriesPreviewNotBody(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)

	s.cfg.Data.IssueMirror = func(_ string, _ int, withBody bool) IssueMirrorRow {
		row := IssueMirrorRow{
			Labels:      []string{"loop/plan"},
			Title:       "a title",
			State:       "open",
			BodyPreview: "the stored preview",
			OK:          true,
		}
		if withBody {
			row.Body = "the stored preview\n\nand much more markdown"
		}
		return row
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var page struct {
		Issues []struct {
			Number      int    `json:"number"`
			Body        string `json:"body"`
			BodyPreview string `json:"bodyPreview"`
			PlanDefect  string `json:"planDefect"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(page.Issues) != 1 {
		t.Fatalf("got %d issues, want 1", len(page.Issues))
	}
	got := page.Issues[0]
	if got.BodyPreview != "the stored preview" {
		t.Errorf("list payload bodyPreview = %q, want the stored preview", got.BodyPreview)
	}
	if got.Body != "" {
		t.Errorf("list payload still carries the body (%d bytes); that read is the cost #1452 removes", len(got.Body))
	}
	if got.PlanDefect != "" {
		t.Errorf("list payload computed planDefect = %q; it is detail-only", got.PlanDefect)
	}
}

// TestDetailPayloadCarriesBody is the other half: the endpoint that renders the
// markdown must still receive it, and its preview must agree with the list's.
func TestDetailPayloadCarriesBody(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)

	const body = "the stored preview\n\nand much more markdown"
	s.cfg.Data.IssueMirror = func(_ string, _ int, withBody bool) IssueMirrorRow {
		row := IssueMirrorRow{Title: "a title", State: "open", BodyPreview: "the stored preview", OK: true}
		if withBody {
			row.Body = body
		}
		return row
	}

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/7", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var det struct {
		Issue struct {
			Body        string `json:"body"`
			BodyPreview string `json:"bodyPreview"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &det); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if det.Issue.Body != body {
		t.Errorf("detail payload body = %q, want the full markdown", det.Issue.Body)
	}
	if det.Issue.BodyPreview != "the stored preview" {
		t.Errorf("detail payload bodyPreview = %q, want it to agree with the list", det.Issue.BodyPreview)
	}
}
