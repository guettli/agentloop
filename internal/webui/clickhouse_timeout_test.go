package webui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestWithContextTimeoutCancelsHungHandler pins the /explore backstop from issue
// #1018: the middleware hands the wrapped handler a context that is cancelled
// once the deadline fires, so a workbench query against a hung ClickHouse is
// unblocked instead of pinning the response thread indefinitely.
func TestWithContextTimeoutCancelsHungHandler(t *testing.T) {
	var gotErr error
	blocked := make(chan struct{})
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		gotErr = r.Context().Err()
		close(blocked)
	})

	wrapped := withContextTimeout(20*time.Millisecond, handler)
	req := httptest.NewRequest(http.MethodGet, "/explore/api/query", nil)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		wrapped.ServeHTTP(rec, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after the context timeout fired")
	}
	<-blocked
	if !errors.Is(gotErr, context.DeadlineExceeded) {
		t.Errorf("wrapped handler context error = %v, want context.DeadlineExceeded", gotErr)
	}
}

// TestWithContextTimeoutFastPathUnaffected: a handler that returns before the
// deadline is left alone — the middleware only bounds the slow case.
func TestWithContextTimeoutFastPathUnaffected(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	wrapped := withContextTimeout(time.Hour, handler)
	req := httptest.NewRequest(http.MethodGet, "/explore/", nil)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "ok" {
		t.Errorf("body = %q, want %q", rec.Body.String(), "ok")
	}
}
