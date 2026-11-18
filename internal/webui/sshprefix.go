package webui

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/guettli/agentloop/internal/buildinfo"
)

// sshAliasPrefixRe: what a host alias prefix may contain (#1546). Lowercase,
// because VS Code lowercases the host of a vscode-remote URI.
var sshAliasPrefixRe = regexp.MustCompile(`^[a-z0-9.-]+$`)

// validSSHAliasPrefix checks a prefix for `Host <prefix>--*`. "--" is
// refused: with it, prefix "acme" would be a prefix of "acme--foo", and the
// block `Host acme--*` would catch the other daemon's aliases.
func validSSHAliasPrefix(p string) error {
	switch {
	case p == "":
		return errors.New("empty")
	case !sshAliasPrefixRe.MatchString(p):
		return fmt.Errorf("%q: only a-z, 0-9, '.' and '-'", p)
	case strings.Contains(p, "--"):
		return fmt.Errorf("%q contains \"--\"", p)
	case strings.HasPrefix(p, "-") || strings.HasSuffix(p, "-"):
		return fmt.Errorf("%q starts or ends with '-'", p)
	}
	return nil
}

// sshAliasPrefix is this daemon's prefix for ssh host aliases,
// <prefix>--<repo>--<workspace> (#1516 B4, #1546): Config.SSHAliasPrefix, else
// the host of the public origin (the first https origin, else the first
// one) with a non-default port appended as -<port>. Different daemons thus
// get different prefixes without configuration, so one developer machine
// can hold a `Host <prefix>--*` block per daemon.
func (s *Server) sshAliasPrefix() (string, error) {
	if p := s.cfg.SSHAliasPrefix; p != "" {
		if err := validSSHAliasPrefix(p); err != nil {
			return "", fmt.Errorf("--ssh-alias-prefix: %w", err)
		}
		return p, nil
	}
	origin := ""
	for _, o := range s.cfg.Origins {
		if strings.HasPrefix(o, "https://") {
			origin = o
			break
		}
	}
	if origin == "" && len(s.cfg.Origins) > 0 {
		origin = s.cfg.Origins[0]
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("no origin to derive the ssh alias prefix from; set --ssh-alias-prefix")
	}
	p := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != defaultPort[u.Scheme] {
		p += "-" + port
	}
	if err := validSSHAliasPrefix(p); err != nil {
		return "", fmt.Errorf("ssh alias prefix from origin %s: %w; set --ssh-alias-prefix", origin, err)
	}
	return p, nil
}

type serverInfo struct {
	Version        string `json:"version"`
	SSHAliasPrefix string `json:"sshAliasPrefix,omitempty"`
	// SSHAliasError says why there is no prefix (then the Web UI shows
	// per-workspace ssh blocks only).
	SSHAliasError string `json:"sshAliasError,omitempty"`
}

func (s *Server) serverInfo() serverInfo {
	info := serverInfo{Version: buildinfo.Get().Version}
	if p, err := s.sshAliasPrefix(); err != nil {
		info.SSHAliasError = err.Error()
	} else {
		info.SSHAliasPrefix = p
	}
	return info
}

// handleServerInfo (GET /api/v1/server-info, unauthenticated) is server
// configuration a client needs before or regardless of sign-in.
func (s *Server) handleServerInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.serverInfo())
}

// defaultPort is the port a URL may omit, per scheme.
var defaultPort = map[string]string{"https": "443", "http": "80"}
