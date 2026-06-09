// Package notify sends supervisor notifications via shoutrrr URLs
// (mail, Telegram, Slack, ...). One notifier wraps the union of every
// configured URL so a single Notify call fans out to every channel.
package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/containrrr/shoutrrr"
	"github.com/containrrr/shoutrrr/pkg/router"
	"github.com/containrrr/shoutrrr/pkg/types"
)

// Notifier delivers one message to every configured channel. Notify is
// idempotent in the sense that the caller is expected to dedupe across ticks
// (see internal/loop's notifySupervisor): this layer only owns the send.
type Notifier interface {
	Notify(ctx context.Context, title, body string) error
}

// New parses every shoutrrr URL once and returns a Notifier that fans out a
// single Notify call to all of them. An empty list returns a no-op notifier
// so callers do not need to nil-check.
func New(urls []string) (Notifier, error) {
	if len(urls) == 0 {
		return noop{}, nil
	}
	sender, err := shoutrrr.CreateSender(urls...)
	if err != nil {
		return nil, fmt.Errorf("create notifier: %w", err)
	}
	return &shoutrrrNotifier{sender: sender}, nil
}

// Validate parses every URL with shoutrrr to surface misconfigurations at
// config-load time rather than only at the first send attempt. It does not
// retain any state.
func Validate(urls []string) error {
	for i, u := range urls {
		if _, err := shoutrrr.CreateSender(u); err != nil {
			return fmt.Errorf("supervisorNotifyURLs[%d]: %w", i, err)
		}
	}
	return nil
}

type shoutrrrNotifier struct {
	sender *router.ServiceRouter
}

// Notify sends body to every configured channel. Per-channel errors are joined
// so a partial outage (e.g. SMTP down, Telegram up) still notifies the working
// channels and reports what failed. The ctx is honoured by checking
// cancellation before the send; shoutrrr's services do not accept a context.
func (n *shoutrrrNotifier) Notify(ctx context.Context, title, body string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	params := types.Params{}
	if title != "" {
		params["title"] = title
	}
	var errs []error
	for _, err := range n.sender.Send(body, &params) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// noop is returned when no URLs are configured so the runner can call Notify
// unconditionally without guarding on nil.
type noop struct{}

func (noop) Notify(context.Context, string, string) error { return nil }

// JoinForLog renders a notify error joined from per-channel failures as a
// single line, so the leader's log stays greppable.
func JoinForLog(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	return strings.ReplaceAll(msg, "\n", "; ")
}
