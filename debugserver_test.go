package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"
)

func TestStartDebugServerDisabledByDefault(t *testing.T) {
	if err := startDebugServer(t.Context(), ""); err != nil {
		t.Fatalf("empty addr must be a no-op, got %v", err)
	}
}

func TestStartDebugServerServesProfiles(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Port 0: let the kernel pick, so the test cannot collide with anything.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	if err := startDebugServer(ctx, addr); err != nil {
		t.Fatal(err)
	}
	// The rates must actually be set, or block/mutex profiles come back empty
	// and the endpoint looks broken rather than idle.
	if got := runtime.SetMutexProfileFraction(-1); got != mutexProfileFraction {
		t.Errorf("mutex profile fraction = %d, want %d", got, mutexProfileFraction)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	for _, path := range []string{
		"/debug/pprof/heap",
		"/debug/pprof/goroutine",
		"/debug/pprof/block",
		"/debug/pprof/mutex",
		"/debug/pprof/cmdline",
	} {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d", path, resp.StatusCode)
		}
		if path != "/debug/pprof/cmdline" && len(body) == 0 {
			t.Errorf("GET %s: empty profile", path)
		}
	}
}

func TestStartDebugServerRejectsBadAddr(t *testing.T) {
	if err := startDebugServer(t.Context(), "definitely-not-an-addr"); err == nil {
		t.Error("an unusable address must fail loudly, not start silently")
	}
}
