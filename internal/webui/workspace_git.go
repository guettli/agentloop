package webui

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/auth"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/gitcred"
)

// Read-only git proxy for workspace clones (#1516 B3). A workspace Pod has no
// forge credential (podspec.go workspaceEnv), so its clone-repo init container
// could only clone public repos. Instead the daemon proxies git's smart-HTTP
// fetch to the forge with its own token: the Pod gets a short-lived token that
// lets it fetch from this one repo, nothing else, and the forge token never
// leaves the daemon. Pushing is not proxied; developers push with their own
// credentials.

// workspaceGitPrefix is the proxy's URL path; the repo's name follows.
const workspaceGitPrefix = "/workspace-git/"

// workspaceGitTokenTTL bounds how long a workspace's clone token works. It
// only has to outlive scheduling, the image pull and clone-repo's retries.
const workspaceGitTokenTTL = time.Hour

// workspaceGitURL is the clone URL a workspace of repo uses: the daemon's
// first configured browser origin, because a workspace may run on another
// cluster. "" without an https origin, and then there is no proxy.
func (s *Server) workspaceGitURL(repo string) string {
	for _, o := range s.cfg.Origins {
		if strings.HasPrefix(o, "https://") {
			return strings.TrimSuffix(o, "/") + workspaceGitPrefix + url.PathEscape(repo)
		}
	}
	return ""
}

// workspaceGitKey derives the proxy's HMAC key from the token encryption key,
// so a token sealed for one purpose cannot be replayed for the other. Nil when
// the daemon has no key: then there is no proxy and clones go to the forge.
func (s *Server) workspaceGitKey() []byte {
	if len(s.cfg.TokenEncKey) == 0 {
		return nil
	}
	m := hmac.New(sha256.New, s.cfg.TokenEncKey)
	m.Write([]byte("agentloop workspace git proxy v1"))
	return m.Sum(nil)
}

// mintWorkspaceGitToken returns a token that lets a workspace fetch repo
// until now+workspaceGitTokenTTL, or "" when the proxy is off.
func (s *Server) mintWorkspaceGitToken(repo string, now time.Time) string {
	key := s.workspaceGitKey()
	if key == nil {
		return ""
	}
	exp := strconv.FormatInt(now.Add(workspaceGitTokenTTL).Unix(), 10)
	return exp + "." + workspaceGitMAC(key, repo, exp)
}

func workspaceGitMAC(key []byte, repo, exp string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(repo + "\x00" + exp))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// checkWorkspaceGitToken reports whether tok was minted for repo and has not
// expired.
func (s *Server) checkWorkspaceGitToken(repo, tok string, now time.Time) bool {
	key := s.workspaceGitKey()
	exp, mac, ok := strings.Cut(tok, ".")
	if key == nil || !ok {
		return false
	}
	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || !now.Before(time.Unix(unix, 0)) {
		return false
	}
	return hmac.Equal([]byte(mac), []byte(workspaceGitMAC(key, repo, exp)))
}

// handleWorkspaceGit proxies the two requests of a smart-HTTP fetch —
// GET info/refs?service=git-upload-pack and POST git-upload-pack — to the
// repo's forge URL. Everything else, receive-pack (push) included, is 404.
func (s *Server) handleWorkspaceGit(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("repo")
	op := r.PathValue("op")
	switch {
	case r.Method == http.MethodGet && op == "info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
	case r.Method == http.MethodPost && op == "git-upload-pack":
	default:
		http.NotFound(w, r)
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !s.checkWorkspaceGitToken(repo, tok, s.now()) {
		http.Error(w, "invalid or expired workspace git token", http.StatusUnauthorized)
		return
	}
	if s.cfg.ConfigDB == nil {
		http.Error(w, "config DB unavailable", http.StatusServiceUnavailable)
		return
	}
	cfg, err := s.cfg.ConfigDB.LoadOne(r.Context(), repo)
	if errors.Is(err, configdb.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "load repo config", http.StatusInternalServerError)
		return
	}
	if cfg.Config == nil {
		http.Error(w, "repo has no config", http.StatusInternalServerError)
		return
	}
	target, err := url.Parse(strings.TrimSuffix(cfg.Config.RepoURL, "/"))
	if err != nil || target.Scheme != "https" || target.Host == "" {
		http.Error(w, "repo has no https URL to fetch from", http.StatusBadGateway)
		return
	}
	token := auth.TokenForDomain(target.Hostname())
	proxy := &httputil.ReverseProxy{
		Transport: s.workspaceGitTransport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = target.JoinPath(op)
			pr.Out.URL.RawQuery = ""
			if op == "info/refs" {
				pr.Out.URL.RawQuery = "service=git-upload-pack"
			}
			pr.Out.Host = target.Host
			// Only what git's fetch needs goes upstream: no cookies, and the
			// workspace token is replaced by the daemon's forge token.
			keep := http.Header{}
			for _, h := range []string{"Accept", "Accept-Encoding", "Content-Type", "Content-Encoding", "Git-Protocol", "User-Agent"} {
				if v := pr.In.Header.Values(h); len(v) > 0 {
					keep[h] = v
				}
			}
			pr.Out.Header = keep
			if token != "" {
				pr.Out.SetBasicAuth(gitcred.UsernameForHost(target.Hostname()), token)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			// A forge 401/403 would make git prompt for credentials that the
			// workspace does not have, and a redirect would send git (with
			// its token header) straight to the forge: report both as the
			// proxy's failure.
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
				(resp.StatusCode >= 300 && resp.StatusCode < 400) {
				return fmt.Errorf("forge answered %s", resp.Status)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.WarnContext(r.Context(), "workspace git proxy", "component", "webui", "repo", repo, "err", err)
			http.Error(w, "fetch from the forge failed", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}
