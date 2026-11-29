package webui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/webui/store"
)

// Device login for `agentloop login` (#1516 B4): the CLI starts a login,
// shows a short user code and polls; a signed-in user types the code on the
// /cli-login page and approves; the daemon then mints a token with the ssh
// scope (and stores the CLI's public key) for that user, and hands the token
// to the next poll, once.
//
// The code is typed, never put into a link: a link with the code prefilled
// would let anyone who started a login get it approved by sending the link
// to a signed-in user. The page shows the client name and key fingerprint.
const (
	cliLoginTTL        = 10 * time.Minute
	cliLoginInterval   = 2 * time.Second
	cliLoginMaxPending = 200
	// cliLoginMaxPerSource caps pending logins per client address, so one
	// source cannot fill cliLoginMaxPending and lock everyone else out.
	cliLoginMaxPerSource = 5
	cliLoginTokenTTL     = 90 * 24 * time.Hour
	cliLoginMaxClient    = 64
	// cliLoginCodeAlphabet has no vowels (no words) and no look-alikes.
	cliLoginCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	cliLoginCodeLen      = 8
)

const (
	cliLoginPending  = "pending"
	cliLoginApproved = "approved"
	cliLoginDenied   = "denied"
	cliLoginExpired  = "expired"
)

type cliLogin struct {
	deviceHash  [32]byte
	userCode    string
	client      string
	publicKey   *store.SSHKey
	expires     time.Time
	status      string
	user        string
	token       string
	tokenID     string
	keyAdded    bool
	keyProblem  string
	delivered   bool
	createdFrom string
}

// cliLogins holds the pending logins in memory: a daemon restart drops them
// and the CLI starts over.
type cliLogins struct {
	mu       sync.Mutex
	byCode   map[string]*cliLogin
	byDevice map[[32]byte]*cliLogin
}

func newCLILogins() *cliLogins {
	return &cliLogins{byCode: map[string]*cliLogin{}, byDevice: map[[32]byte]*cliLogin{}}
}

func (c *cliLogins) removeLocked(l *cliLogin) {
	delete(c.byCode, l.userCode)
	delete(c.byDevice, l.deviceHash)
}

// gcLocked drops delivered logins and those past their expiry (approved ones
// a little later, so a CLI that polls late still gets its token). It returns
// the IDs of tokens minted for approved logins nobody collected; the caller
// revokes them outside the lock.
func (c *cliLogins) gcLocked(now time.Time) (revoke []string) {
	for _, l := range c.byCode {
		if l.delivered || now.After(l.expires.Add(cliLoginInterval*5)) {
			if l.status == cliLoginApproved && !l.delivered && l.tokenID != "" {
				revoke = append(revoke, l.tokenID)
			}
			c.removeLocked(l)
		}
	}
	return revoke
}

// revokeUncollected deletes tokens whose login was approved but never picked
// up by the CLI. The SSH key stays: the user approved it.
func (s *Server) revokeUncollected(ctx context.Context, ids []string) {
	for _, id := range ids {
		if err := s.cfg.Store.DeleteToken(id); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "cli login: revoke uncollected token", "component", "webui", "err", err)
		}
	}
}

func randomUserCode() (string, error) {
	b := make([]byte, cliLoginCodeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, cliLoginCodeLen)
	for i, v := range b {
		// 256 % 20 != 0: the bias is under 2% per character, irrelevant for
		// a code that lives ten minutes and only matches a signed-in user's
		// own approval.
		out[i] = cliLoginCodeAlphabet[int(v)%len(cliLoginCodeAlphabet)]
	}
	return string(out), nil
}

// normalizeUserCode accepts the code as typed: any case, with dashes or
// spaces.
func normalizeUserCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if r == '-' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatUserCode(code string) string {
	if len(code) != cliLoginCodeLen {
		return code
	}
	return code[:4] + "-" + code[4:]
}

type cliLoginStartRequest struct {
	Client    string `json:"client"`
	PublicKey string `json:"publicKey,omitempty"`
}

type cliLoginStartResponse struct {
	DeviceCode      string `json:"deviceCode"`
	UserCode        string `json:"userCode"`
	VerificationURL string `json:"verificationUrl"`
	ExpiresIn       int    `json:"expiresIn"`
	Interval        int    `json:"interval"`
	// SSHAliasPrefix is the daemon's prefix for the ~/.ssh/config block the
	// CLI prints; empty when the daemon has none (sshprefix.go).
	SSHAliasPrefix string `json:"sshAliasPrefix,omitempty"`
}

// handleCLILoginStart (POST /api/v1/cli-login/start, unauthenticated) opens a
// login. The device code is the CLI's secret for polling; only its hash is
// kept.
func (s *Server) handleCLILoginStart(w http.ResponseWriter, r *http.Request) {
	var body cliLoginStartRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	client := strings.TrimSpace(body.Client)
	if client == "" || len(client) > cliLoginMaxClient || strings.ContainsFunc(client, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		writeJSONError(w, http.StatusBadRequest, "client must be 1 to 64 printable characters")
		return
	}
	now := s.now()
	var key *store.SSHKey
	if strings.TrimSpace(body.PublicKey) != "" {
		k, err := store.ParseSSHKey(body.PublicKey, now)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		key = k
	}
	device := make([]byte, 32)
	if _, err := rand.Read(device); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	deviceCode := base64.RawURLEncoding.EncodeToString(device)
	l := &cliLogin{
		deviceHash:  sha256.Sum256([]byte(deviceCode)),
		client:      client,
		publicKey:   key,
		expires:     now.Add(cliLoginTTL),
		status:      cliLoginPending,
		createdFrom: clientIP(r),
	}
	c := s.cliLogins
	c.mu.Lock()
	revoke := c.gcLocked(now)
	fromSource := 0
	for _, x := range c.byCode {
		if x.createdFrom == l.createdFrom && x.status == cliLoginPending {
			fromSource++
		}
	}
	if len(c.byCode) >= cliLoginMaxPending || fromSource >= cliLoginMaxPerSource {
		c.mu.Unlock()
		s.revokeUncollected(r.Context(), revoke)
		writeJSONError(w, http.StatusTooManyRequests, "too many logins in progress; try again in a few minutes")
		return
	}
	for {
		code, err := randomUserCode()
		if err != nil {
			c.mu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if _, taken := c.byCode[code]; !taken {
			l.userCode = code
			break
		}
	}
	c.byCode[l.userCode] = l
	c.byDevice[l.deviceHash] = l
	c.mu.Unlock()
	s.revokeUncollected(r.Context(), revoke)
	slog.InfoContext(r.Context(), "cli login started", "component", "webui", "client", client, "from", l.createdFrom)
	writeJSON(w, http.StatusCreated, cliLoginStartResponse{
		DeviceCode:      deviceCode,
		UserCode:        formatUserCode(l.userCode),
		VerificationURL: s.cliLoginURL(r),
		ExpiresIn:       int(cliLoginTTL / time.Second),
		Interval:        int(cliLoginInterval / time.Second),
		SSHAliasPrefix:  s.serverInfo().SSHAliasPrefix,
	})
}

// cliLoginURL is the page the user approves on: on the first https origin
// the daemon is configured with, else the request's own host.
func (s *Server) cliLoginURL(r *http.Request) string {
	for _, o := range s.cfg.Origins {
		if strings.HasPrefix(o, "https://") {
			return strings.TrimRight(o, "/") + "/cli-login"
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/cli-login"
}

// clientIP is where a login was started from: shown on the approval page and
// the key of the per-source cap. Behind the ingress the last X-Forwarded-For
// entry is the one the proxy added; earlier ones come from the client and
// prove nothing. Reached directly, the header could be forged, so the page
// labels it as seen by the server.
func clientIP(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		parts := strings.Split(f, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

type cliLoginPollResponse struct {
	Status   string `json:"status"`
	Token    string `json:"token,omitempty"`
	User     string `json:"user,omitempty"`
	KeyAdded bool   `json:"keyAdded,omitempty"`
	// KeyProblem says why the public key was not stored (already stored, too
	// many keys); the token works regardless.
	KeyProblem string `json:"keyProblem,omitempty"`
}

// handleCLILoginPoll (POST /api/v1/cli-login/poll, unauthenticated; the device
// code is the credential) reports a login's state and hands out the token
// once.
func (s *Server) handleCLILoginPoll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceCode string `json:"deviceCode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil || body.DeviceCode == "" {
		writeJSONError(w, http.StatusBadRequest, "deviceCode is required")
		return
	}
	h := sha256.Sum256([]byte(body.DeviceCode))
	now := s.now()
	c := s.cliLogins
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.byDevice[h]
	if l == nil || l.delivered {
		writeJSON(w, http.StatusOK, cliLoginPollResponse{Status: cliLoginExpired})
		return
	}
	switch {
	case l.status == cliLoginApproved:
		l.delivered = true
		c.removeLocked(l)
		writeJSON(w, http.StatusOK, cliLoginPollResponse{
			Status: cliLoginApproved, Token: l.token, User: l.user, KeyAdded: l.keyAdded, KeyProblem: l.keyProblem,
		})
	case l.status == cliLoginDenied:
		c.removeLocked(l)
		writeJSON(w, http.StatusOK, cliLoginPollResponse{Status: cliLoginDenied})
	case now.After(l.expires):
		c.removeLocked(l)
		writeJSON(w, http.StatusOK, cliLoginPollResponse{Status: cliLoginExpired})
	default:
		writeJSON(w, http.StatusOK, cliLoginPollResponse{Status: cliLoginPending})
	}
}

// cliLoginCSRF rejects cross-origin browser requests (Sec-Fetch-Site, else
// Origin against Host). SameSite=Lax alone lets same-site pages (sibling
// subdomains) post with the session cookie, and approving mints a credential.
var cliLoginCSRF = http.NewCrossOriginProtection()

// cliLoginBrowser is the signed-in user behind a /cli-login page request: a
// browser session only, never a bearer token, so a token cannot approve
// logins (and so mint more tokens). The request must be same-origin JSON: a
// form cannot send application/json, and fetch can only with CORS, which the
// daemon does not allow.
func (s *Server) cliLoginBrowser(w http.ResponseWriter, r *http.Request) (string, bool) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return "", false
	}
	if err := cliLoginCSRF.Check(r); err != nil {
		writeJSONError(w, http.StatusForbidden, "cross-origin request refused")
		return "", false
	}
	p, ok := s.authenticatedPrincipal(r)
	if !ok || !p.viaCookie {
		writeJSONError(w, http.StatusUnauthorized, "sign in to the Web UI to approve a CLI login")
		return "", false
	}
	return p.username, true
}

type cliLoginDetails struct {
	UserCode       string    `json:"userCode"`
	Client         string    `json:"client"`
	KeyFingerprint string    `json:"keyFingerprint,omitempty"`
	KeyComment     string    `json:"keyComment,omitempty"`
	From           string    `json:"from"`
	ExpiresAt      time.Time `json:"expiresAt"`
}

// lookupPendingLocked finds a pending, unexpired login by its user code.
func (c *cliLogins) lookupPendingLocked(code string, now time.Time) (*cliLogin, error) {
	l := c.byCode[normalizeUserCode(code)]
	if l == nil || l.delivered || now.After(l.expires) {
		return nil, errors.New("no login with this code: check the code, or run agentloop login again")
	}
	if l.status != cliLoginPending {
		return nil, errors.New("this login was already " + l.status)
	}
	return l, nil
}

// handleCLILoginLookup (POST /api/v1/cli-login/lookup) shows what the user is
// about to approve.
func (s *Server) handleCLILoginLookup(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.cliLoginBrowser(w, r); !ok {
		return
	}
	var body struct {
		UserCode string `json:"userCode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	c := s.cliLogins
	c.mu.Lock()
	defer c.mu.Unlock()
	l, err := c.lookupPendingLocked(body.UserCode, s.now())
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	d := cliLoginDetails{UserCode: formatUserCode(l.userCode), Client: l.client, From: l.createdFrom, ExpiresAt: l.expires}
	if l.publicKey != nil {
		d.KeyFingerprint, d.KeyComment = l.publicKey.Fingerprint, l.publicKey.Comment
	}
	writeJSON(w, http.StatusOK, d)
}

// handleCLILoginDecide (POST /api/v1/cli-login/decide) approves or denies a
// login. Approving mints a token with only the ssh scope for the signed-in
// user and stores the CLI's public key among the user's SSH keys.
func (s *Server) handleCLILoginDecide(w http.ResponseWriter, r *http.Request) {
	user, ok := s.cliLoginBrowser(w, r)
	if !ok {
		return
	}
	var body struct {
		UserCode string `json:"userCode"`
		Approve  bool   `json:"approve"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	now := s.now()
	c := s.cliLogins
	c.mu.Lock()
	defer c.mu.Unlock()
	l, err := c.lookupPendingLocked(body.UserCode, now)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if !body.Approve {
		l.status = cliLoginDenied
		slog.InfoContext(r.Context(), "cli login denied", "component", "webui", "user", user, "client", l.client)
		writeJSON(w, http.StatusOK, map[string]any{"status": cliLoginDenied})
		return
	}
	// Minted under the lock: a store write is quick, and it keeps a second
	// decide for the same code from minting a second token.
	tok, plaintext, err := s.cfg.Store.NewToken(user, "agentloop login "+l.client, []string{store.TokenScopeSSH}, now.Add(cliLoginTokenTTL), now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if l.publicKey != nil {
		switch err := s.cfg.Store.AddSSHKey(user, *l.publicKey); {
		case err == nil:
			l.keyAdded = true
		case errors.Is(err, store.ErrSSHKeyExists):
			l.keyProblem = "the key was already stored"
		case errors.Is(err, store.ErrTooManySSHKeys):
			l.keyProblem = err.Error()
		default:
			l.keyProblem = "storing the key failed: " + err.Error()
		}
	}
	l.status, l.user, l.token, l.tokenID = cliLoginApproved, user, plaintext, tok.ID
	slog.InfoContext(r.Context(), "cli login approved", "component", "webui", "user", user, "client", l.client, "key_added", l.keyAdded)
	writeJSON(w, http.StatusOK, map[string]any{"status": cliLoginApproved, "keyAdded": l.keyAdded, "keyProblem": l.keyProblem})
}
