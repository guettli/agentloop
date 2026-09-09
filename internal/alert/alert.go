// Package alert turns a Prometheus Alertmanager webhook delivery into an
// agentloop issue: it parses the payload, renders a factual machine-generated
// summary (the "traditional summarizer" — no AI), and deduplicates the firing
// group onto a single open issue so a flapping alert updates one ticket rather
// than spamming new ones.
//
// The package is deliberately narrow and free of agentloop's daemon/webui
// wiring: Parse + Render are pure functions over the payload, and Ingest takes
// a small Tracker interface so it can be unit-tested with a fake and reused
// from the daemon's alert receiver (see internal/webui handleAlert and the
// daemon's OnAlert callback). The agent that later works the issue is the `sre`
// built-in prompt (internal/config/defaults/sre.md, issue #1166).
package alert

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// StatusFiring / StatusResolved are the two values Alertmanager sets on the
// top-level payload and on each alert.
const (
	StatusFiring   = "firing"
	StatusResolved = "resolved"
)

// Notification is the JSON body Alertmanager POSTs to a webhook receiver
// (schema version 4). Only the fields agentloop uses are decoded; unknown
// fields are ignored.
type Notification struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Status            string            `json:"status"`
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []Alert           `json:"alerts"`
}

// Alert is one entry in Notification.Alerts.
type Alert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// Parse decodes an Alertmanager webhook body. It rejects a payload that is not
// valid JSON, carries no alerts, or has no resolvable alert name (an alert with
// neither a groupLabels/commonLabels `alertname` nor a per-alert one is not
// something agentloop can title or deduplicate).
func Parse(body []byte) (*Notification, error) {
	var n Notification
	if err := json.Unmarshal(body, &n); err != nil {
		return nil, fmt.Errorf("decode alertmanager payload: %w", err)
	}
	if len(n.Alerts) == 0 {
		return nil, fmt.Errorf("alertmanager payload carries no alerts")
	}
	if n.AlertName() == "" {
		return nil, fmt.Errorf("alertmanager payload has no resolvable alertname")
	}
	return &n, nil
}

// AlertName resolves the alert's name from, in order, groupLabels, commonLabels
// and the first alert's own labels. Alertmanager groups by alertname by default
// so groupLabels usually carries it.
func (n *Notification) AlertName() string {
	if v := n.GroupLabels["alertname"]; v != "" {
		return v
	}
	if v := n.CommonLabels["alertname"]; v != "" {
		return v
	}
	for _, a := range n.Alerts {
		if v := a.Labels["alertname"]; v != "" {
			return v
		}
	}
	return ""
}

// Severity resolves the alert's severity label from commonLabels, then
// groupLabels, then the first alert. Empty when no severity label is set.
func (n *Notification) Severity() string {
	if v := n.CommonLabels["severity"]; v != "" {
		return v
	}
	if v := n.GroupLabels["severity"]; v != "" {
		return v
	}
	for _, a := range n.Alerts {
		if v := a.Labels["severity"]; v != "" {
			return v
		}
	}
	return ""
}

// Firing reports whether the group is currently firing. Alertmanager sets the
// top-level status to "firing" while any alert in the group is active and
// "resolved" once all have cleared.
func (n *Notification) Firing() bool {
	return !strings.EqualFold(n.Status, StatusResolved)
}

// Fingerprints returns the per-alert fingerprints in payload order, skipping
// empties. Recorded in the issue body so a human (and a future dedup refinement)
// can tie the ticket back to the exact Alertmanager alerts.
func (n *Notification) Fingerprints() []string {
	fps := make([]string, 0, len(n.Alerts))
	for _, a := range n.Alerts {
		if a.Fingerprint != "" {
			fps = append(fps, a.Fingerprint)
		}
	}
	return fps
}

// sortedPairs returns the map as key/value pairs sorted by key, so a rendered
// summary is deterministic regardless of JSON map iteration order.
func sortedPairs(m map[string]string) [][2]string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([][2]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, [2]string{k, m[k]})
	}
	return pairs
}
