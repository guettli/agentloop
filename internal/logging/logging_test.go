package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// New returns a logger writing to w.
func New(w io.Writer, o Options) *slog.Logger {
	ho := &slog.HandlerOptions{Level: o.Level, AddSource: o.AddSource}

	var base slog.Handler
	if o.JSON {
		base = slog.NewJSONHandler(w, ho)
	} else {
		base = slog.NewTextHandler(w, ho)
	}

	return slog.New(&handler{Handler: base})
}

// ghToken is a syntactically valid GitHub PAT shape. It is fake, but it must
// match redact's token pattern or these tests prove nothing.
const ghToken = "ghp_0123456789abcdefghijklmnopqrstuvwxyzA"

// logJSON runs one log call through the real handler and returns the decoded
// record, so assertions are made against what actually reaches the writer.
func logJSON(t *testing.T, fn func(l *slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	fn(New(&buf, Options{JSON: true}))

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("handler wrote non-JSON %q: %v", buf.String(), err)
	}
	return got
}

func TestRedactsMessage(t *testing.T) {
	got := logJSON(t, func(l *slog.Logger) {
		l.Info("clone failed for " + ghToken)
	})

	msg, _ := got["msg"].(string)
	if strings.Contains(msg, ghToken) {
		t.Fatalf("token survived in message: %q", msg)
	}
	if !strings.Contains(msg, "***") {
		t.Fatalf("message not redacted: %q", msg)
	}
}

func TestRedactsStringAttr(t *testing.T) {
	got := logJSON(t, func(l *slog.Logger) {
		l.Info("clone", "url", "https://x:"+ghToken+"@github.com/o/r")
	})

	if url, _ := got["url"].(string); strings.Contains(url, ghToken) {
		t.Fatalf("token survived in string attr: %q", url)
	}
}

// The error case is the one that matters most: nearly every call site logs an
// err, and error strings routinely quote the URL or body that failed.
func TestRedactsErrorAttr(t *testing.T) {
	err := fmt.Errorf("push rejected: %w", errors.New("auth https://u:"+ghToken+"@github.com failed"))

	got := logJSON(t, func(l *slog.Logger) {
		l.Error("push", "err", err)
	})

	e, _ := got["err"].(string)
	if strings.Contains(e, ghToken) {
		t.Fatalf("token survived in error attr: %q", e)
	}
	if !strings.Contains(e, "push rejected") {
		t.Fatalf("redaction ate the error message: %q", e)
	}
}

// Attributes bound with With() are formatted by the underlying handler and
// would bypass Handle entirely, so WithAttrs has to redact them itself.
func TestRedactsWithAttrs(t *testing.T) {
	got := logJSON(t, func(l *slog.Logger) {
		l.With("token", ghToken).Info("tick")
	})

	if tok, _ := got["token"].(string); strings.Contains(tok, ghToken) {
		t.Fatalf("token survived a With() attr: %q", tok)
	}
}

func TestRedactsInsideGroup(t *testing.T) {
	got := logJSON(t, func(l *slog.Logger) {
		l.Info("tick", slog.Group("forge", slog.String("token", ghToken)))
	})

	grp, ok := got["forge"].(map[string]any)
	if !ok {
		t.Fatalf("group missing from record: %v", got)
	}
	if tok, _ := grp["token"].(string); strings.Contains(tok, ghToken) {
		t.Fatalf("token survived inside a group: %q", tok)
	}
}

// Redaction must not corrupt ordinary log lines — it runs on every record, so
// a false positive would be silently mangling output everywhere.
func TestLeavesCleanStringsAlone(t *testing.T) {
	got := logJSON(t, func(l *slog.Logger) {
		l.Info("tick finished", "loop", "gitops", "issues", 3)
	})

	if got["msg"] != "tick finished" {
		t.Errorf("message altered: %q", got["msg"])
	}
	if got["loop"] != "gitops" {
		t.Errorf("attr altered: %q", got["loop"])
	}
	if got["issues"] != float64(3) {
		t.Errorf("non-string attr altered: %v", got["issues"])
	}
}

// Without a tracer provider installed there is no span in the context, so the
// correlation fields must simply be absent rather than empty-string noise.
func TestNoTraceFieldsWithoutSpan(t *testing.T) {
	got := logJSON(t, func(l *slog.Logger) {
		l.InfoContext(context.Background(), "tick")
	})

	if _, ok := got["trace_id"]; ok {
		t.Errorf("trace_id present without a span: %v", got)
	}
}
