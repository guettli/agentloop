package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// JobEvent is one frame from a Job watch stream: the event Type
// (ADDED / MODIFIED / DELETED / BOOKMARK / ERROR) and the Job it carries. The
// daemon's Job-completion wake reads the Job's status + labels to decide
// whether a terminal Job should wake its loop (issue #1287).
type JobEvent struct {
	Type string
	Job  Job
}

// watchFrame is one newline-delimited frame the watch endpoint emits:
// {"type":"MODIFIED","object":{<Job>}}. Object stays raw so a frame whose
// object is not a Job (an ERROR frame carries a Status) is skipped rather than
// failing the whole stream.
type watchFrame struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

// WatchJobs opens a streaming watch over the Jobs in namespace matching
// labelSelector and delivers one JobEvent per frame to out until the stream
// ends — the API server closes an idle watch after a few minutes — the context
// is cancelled, or a transport / decode error occurs. In every case it returns
// so the caller can reconnect (with backoff); a nil return is a clean end (the
// server closed the watch), a non-nil return is an error the caller should log.
//
// The watch is opened from "now": the server first synthesises an ADDED frame
// for every currently-matching Job, then streams changes. That means a Job that
// finished during a brief disconnect is re-observed as ADDED on reconnect, so
// the caller need not track a resourceVersion to avoid missing a completion —
// it dedups terminal Jobs by name instead (issue #1287).
//
// It reuses the client's HTTPClient (Bearer header + TLS config) but clears the
// per-call Timeout for the duration of the stream: httpTimeout would otherwise
// cut the long-lived connection after a few seconds. ctx cancellation and the
// server-side watch timeout still bound the stream's life.
func (c *Client) WatchJobs(ctx context.Context, namespace, labelSelector string, out chan<- JobEvent) error {
	if namespace == "" {
		namespace = c.Namespace
	}
	q := url.Values{}
	q.Set("watch", "1")
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs?%s", namespace, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	hc := c.HTTPClient
	if hc != nil && hc.Timeout != 0 {
		// Copy so the shared Transport/TLS config is reused but the stream is not
		// killed at httpTimeout. The copy is cheap and per-call.
		clone := *hc
		clone.Timeout = 0
		hc = &clone
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		apiErr := &APIError{Code: resp.StatusCode, Status: resp.Status}
		_ = json.Unmarshal(body, apiErr) // best-effort
		if apiErr.Code == 0 {
			apiErr.Code = resp.StatusCode
		}
		return apiErr
	}

	dec := json.NewDecoder(resp.Body)
	for {
		var frame watchFrame
		if err := dec.Decode(&frame); err != nil {
			// EOF is the server closing an idle watch (clean end); a cancelled
			// context is the daemon shutting down. Neither is an error the caller
			// should log — return nil so it reconnects promptly.
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		ev := JobEvent{Type: frame.Type}
		if len(frame.Object) > 0 {
			if err := json.Unmarshal(frame.Object, &ev.Job); err != nil {
				// A frame whose object is not a Job (e.g. an ERROR frame's Status)
				// must not tear down the stream; skip it and keep reading.
				continue
			}
		}
		select {
		case out <- ev:
		case <-ctx.Done():
			return nil
		}
	}
}
