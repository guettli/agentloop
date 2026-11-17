package k8s

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/devcontainersshd"
)

// SSH access to IDE workspaces (saas plan #1516, step B2): the daemon relays
// a WebSocket from `agentloop ssh-proxy` to the workspace Pod's sshd. The
// SSH session runs end-to-end between the developer's client and that sshd;
// the daemon only finds the Pod and copies bytes.

// WorkspaceAuthorizedKeysEnv carries the owner's public keys (one per line)
// into the workspace container; devcontainersshd's launcher authorizes them.
const WorkspaceAuthorizedKeysEnv = "AGENTLOOP_SSHD_AUTHORIZED_KEYS"

// ErrWorkspaceNotReady is returned by WorkspaceSSHTarget while the workspace
// has no running Pod.
var ErrWorkspaceNotReady = errors.New("workspace is not ready")

// WorkspaceSSHTarget returns workspace name of loopName and the address of
// its sshd. A claim agentloop did not create, or of another loop, is
// ErrWorkspaceNotFound.
func WorkspaceSSHTarget(ctx context.Context, client *Client, namespace, loopName, name string) (*Workspace, string, error) {
	var c sandboxClaim
	err := client.do(ctx, http.MethodGet, fmt.Sprintf(sandboxClaimsPath, namespace)+"/"+url.PathEscape(name), nil, &c)
	if IsNotFound(err) {
		return nil, "", ErrWorkspaceNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("k8s: get SandboxClaim %s: %w", name, err)
	}
	for k, v := range workspaceClaimLabels(loopName) {
		if c.Metadata.Labels[k] != v {
			return nil, "", ErrWorkspaceNotFound
		}
	}
	w := c.workspace()
	if !w.Ready || w.Sandbox == "" {
		return &w, "", ErrWorkspaceNotReady
	}
	pod, err := workspacePod(ctx, client, namespace, w.Sandbox)
	if err != nil {
		return &w, "", err
	}
	if pod.Status.PodIP == "" || pod.Status.Phase != "Running" {
		return &w, "", ErrWorkspaceNotReady
	}
	return &w, sshAddr(pod.Status.PodIP), nil
}

func workspacePod(ctx context.Context, client *Client, namespace, name string) (*Pod, error) {
	var pod Pod
	if err := client.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", namespace, url.PathEscape(name)), nil, &pod); err != nil {
		if IsNotFound(err) {
			return nil, ErrWorkspaceNotReady
		}
		return nil, fmt.Errorf("k8s: get Pod %s: %w", name, err)
	}
	return &pod, nil
}

func sshAddr(podIP string) string {
	return net.JoinHostPort(podIP, strconv.Itoa(devcontainersshd.Port))
}

// DialSSH connects to a workspace's sshd. A variable so tests can point it
// at a local listener.
var DialSSH = func(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, "tcp", addr)
}

// sshUserRE matches the launcher's banner addendum, e.g.
// "SSH-2.0-OpenSSH_9.6 agentloop-user=vscode".
var sshUserRE = regexp.MustCompile(`^SSH-2\.0-\S+ .*\bagentloop-user=([a-z_][a-zA-Z0-9_.-]{0,63})\s*$`)

// probeSSHUser reads the sshd's version banner and returns the login name
// in it ("" without one: an image from before B2).
func probeSSHUser(ctx context.Context, addr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := DialSSH(ctx, addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	}
	line, err := bufio.NewReaderSize(conn, 256).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read sshd banner: %w", err)
	}
	if m := sshUserRE.FindStringSubmatch(line); m != nil {
		return m[1], nil
	}
	return "", nil
}

// sshUsers caches probeSSHUser per Pod UID: a Pod's user does not change,
// and the Web UI lists workspaces every few seconds.
var sshUsers = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// fillSSHUser sets w.SSHUser for a ready workspace. Best effort: a Pod or
// sshd that does not answer leaves it empty and is asked again next time.
func fillSSHUser(ctx context.Context, client *Client, namespace string, w *Workspace) {
	pod, err := workspacePod(ctx, client, namespace, w.Sandbox)
	if err != nil || pod.Status.PodIP == "" || pod.Metadata.UID == "" {
		return
	}
	sshUsers.Lock()
	user, ok := sshUsers.m[pod.Metadata.UID]
	sshUsers.Unlock()
	if !ok {
		if user, err = probeSSHUser(ctx, sshAddr(pod.Status.PodIP)); err != nil {
			return
		}
		sshUsers.Lock()
		if len(sshUsers.m) > 1000 {
			sshUsers.m = map[string]string{}
		}
		sshUsers.m[pod.Metadata.UID] = user
		sshUsers.Unlock()
	}
	w.SSHUser = user
}
