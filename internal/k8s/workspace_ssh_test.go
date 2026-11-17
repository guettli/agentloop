package k8s

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

// sshdStub listens on localhost and greets every connection with banner.
func sshdStub(t *testing.T, banner string) (addr string, accepted *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted = &atomic.Int32{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_, _ = c.Write([]byte(banner))
			_ = c.Close()
		}
	}()
	return ln.Addr().String(), accepted
}

// dialTo points DialSSH at addr, whatever address is asked for.
func dialTo(t *testing.T, addr string) {
	t.Helper()
	orig := DialSSH
	DialSSH = func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	t.Cleanup(func() { DialSSH = orig })
}

func readyClaim(name, owner string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{
			"name": name, "uid": "uid-" + name, "creationTimestamp": "2026-11-17T10:00:00Z",
			"labels":      workspaceClaimLabels("acme"),
			"annotations": map[string]any{workspaceOwnerAnnotation: owner, workspaceSSHKeysAnnotation: "1"},
		},
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "SandboxReady"}},
			"sandbox":    map[string]any{"name": name},
		},
	}
}

func runningPod(uid, ip string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"uid": uid},
		"status":   map[string]any{"phase": "Running", "podIP": ip},
	}
}

func TestWorkspaceSSHTarget(t *testing.T) {
	f, c := newFakeClaimAPI(t, true)
	ctx := context.Background()
	f.claims["ws-acme-aaaaaa"] = readyClaim("ws-acme-aaaaaa", "alice")
	f.claims["ws-acme-bbbbbb"] = map[string]any{"metadata": map[string]any{
		"name": "ws-acme-bbbbbb", "labels": workspaceClaimLabels("acme"),
		"annotations": map[string]any{workspaceOwnerAnnotation: "bob"},
	}}
	f.claims["foreign"] = map[string]any{"metadata": map[string]any{"name": "foreign", "labels": map[string]any{"agentloop.io/loop": "acme"}}}
	f.pods = map[string]map[string]any{"ws-acme-aaaaaa": runningPod("pod-a", "10.44.0.7")}

	w, addr, err := WorkspaceSSHTarget(ctx, c, "agentloop", "acme", "ws-acme-aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	if addr != "10.44.0.7:2222" || w.Owner != "alice" || w.SSHKeys != 1 {
		t.Errorf("target = %q %+v", addr, w)
	}
	w, _, err = WorkspaceSSHTarget(ctx, c, "agentloop", "acme", "ws-acme-bbbbbb")
	if !errors.Is(err, ErrWorkspaceNotReady) || w == nil || w.Owner != "bob" {
		t.Errorf("pending: %v %+v", err, w)
	}
	for _, tc := range []struct{ loop, name string }{{"acme", "foreign"}, {"other", "ws-acme-aaaaaa"}, {"acme", "missing"}} {
		if _, _, err := WorkspaceSSHTarget(ctx, c, "agentloop", tc.loop, tc.name); !errors.Is(err, ErrWorkspaceNotFound) {
			t.Errorf("%s/%s: err = %v", tc.loop, tc.name, err)
		}
	}
	// Ready claim, but its Pod is gone or not running yet.
	f.pods["ws-acme-aaaaaa"] = map[string]any{"status": map[string]any{"phase": "Pending"}}
	if _, _, err := WorkspaceSSHTarget(ctx, c, "agentloop", "acme", "ws-acme-aaaaaa"); !errors.Is(err, ErrWorkspaceNotReady) {
		t.Errorf("pending pod: err = %v", err)
	}
	delete(f.pods, "ws-acme-aaaaaa")
	if _, _, err := WorkspaceSSHTarget(ctx, c, "agentloop", "acme", "ws-acme-aaaaaa"); !errors.Is(err, ErrWorkspaceNotReady) {
		t.Errorf("no pod: err = %v", err)
	}
}

func TestProbeSSHUser(t *testing.T) {
	for banner, want := range map[string]string{
		"SSH-2.0-OpenSSH_10.2p1 Ubuntu-2ubuntu3.8 agentloop-user=vscode\r\n": "vscode",
		"SSH-2.0-OpenSSH_9.6 agentloop-user=root\r\n":                        "root",
		"SSH-2.0-OpenSSH_9.6\r\n":                                            "",
		"SSH-2.0-OpenSSH_9.6 agentloop-user=bad;name\r\n":                    "",
	} {
		addr, _ := sshdStub(t, banner)
		got, err := probeSSHUser(context.Background(), addr)
		if err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", banner, got, err, want)
		}
	}
}

// TestProbeSSHUserBounded: a Pod streaming bytes without a newline does not
// make the daemon buffer them.
func TestProbeSSHUserBounded(t *testing.T) {
	addr, _ := sshdStub(t, strings.Repeat("x", 1<<20))
	if user, err := probeSSHUser(context.Background(), addr); err == nil || user != "" {
		t.Errorf("probe = %q, %v; want an error", user, err)
	}
}

// TestListWorkspacesProbeFailureCached: a Pod whose port does not answer is
// asked once per sshProbeRetry, not on every list.
func TestListWorkspacesProbeFailureCached(t *testing.T) {
	dialTo(t, "127.0.0.1:1")
	f, c := newFakeClaimAPI(t, true)
	f.claims["ws-acme-aaaaaa"] = readyClaim("ws-acme-aaaaaa", "alice")
	f.pods = map[string]map[string]any{"ws-acme-aaaaaa": runningPod("pod-dead", "10.44.0.8")}
	if _, err := ListWorkspaces(context.Background(), c, "agentloop", "acme"); err != nil {
		t.Fatal(err)
	}
	sshUsers.Lock()
	e := sshUsers.m["pod-dead"]
	sshUsers.Unlock()
	if e.retryAfter.IsZero() {
		t.Errorf("failure not cached: %+v", e)
	}
}

func TestListWorkspacesSSHUser(t *testing.T) {
	addr, accepted := sshdStub(t, "SSH-2.0-OpenSSH_9.6 agentloop-user=vscode\r\n")
	dialTo(t, addr)
	f, c := newFakeClaimAPI(t, true)
	f.claims["ws-acme-aaaaaa"] = readyClaim("ws-acme-aaaaaa", "alice")
	f.pods = map[string]map[string]any{"ws-acme-aaaaaa": runningPod("pod-list-test", "10.44.0.7")}
	for range 2 {
		list, err := ListWorkspaces(context.Background(), c, "agentloop", "acme")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].SSHUser != "vscode" {
			t.Fatalf("list = %+v", list)
		}
	}
	if n := accepted.Load(); n != 1 {
		t.Errorf("sshd probed %d times, want once per Pod", n)
	}
}
