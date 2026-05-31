// Package signal implements the WebRTC signaling broker.
//
// It is the only new server-side service and it stays deliberately tiny: it
// accepts an agent claiming an ID with a token, accepts a phone joining that
// ID, and forwards opaque SDP/ICE blobs between the two. It never parses or
// stores SDP and never touches the data plane (the DataChannel is peer-to-peer;
// see internal/webrtc/wire).
//
// Rooms are keyed by ID (which equals the wildcard subdomain and the agent ID,
// all the same string). This broker is built for ONE phone per room at a time
// (the agentloop single-user model): a second phone joining replaces the first.
// That lets the forward loop be a direct agent<->phone relay with no per-phone
// routing IDs.
//
// Claim rules: the first agent to claim an ID sets its token hash; a later
// claim must present the same token; a claim is rejected while a live agent
// already holds the ID. Token hashes optionally persist to a file so claims
// survive a broker restart.
package signal

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net/http"
	"sync"

	"github.com/gorilla/websocket"
)

// Role values carried in the ?role= query parameter.
const (
	RoleAgent = "agent"
	RolePhone = "phone"
)

type room struct {
	mu        sync.Mutex
	tokenHash string          // sha256 hex of the claim token ("" until first claim)
	agent     *websocket.Conn // current live answerer, or nil
	phone     *websocket.Conn // current live offerer, or nil (one at a time)
}

// Broker holds the in-memory room map. The zero value is not usable; call New.
type Broker struct {
	mu     sync.Mutex
	rooms  map[string]*room
	up     websocket.Upgrader
	claims ClaimStore
}

// ClaimStore persists id -> token-hash so claims survive a restart. A nil store
// (the default) keeps claims in memory only.
type ClaimStore interface {
	Load() (map[string]string, error)
	Save(id, tokenHash string) error
}

// New returns a Broker. If store is non-nil its persisted claims are loaded so
// previously-claimed IDs keep their token across restarts.
func New(store ClaimStore) (*Broker, error) {
	b := &Broker{
		rooms:  map[string]*room{},
		up:     websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
		claims: store,
	}
	if store == nil {
		return b, nil
	}
	persisted, err := store.Load()
	if err != nil {
		return nil, err
	}
	for id, th := range persisted {
		b.getRoom(id).tokenHash = th
	}
	return b, nil
}

func (b *Broker) getRoom(id string) *room {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.rooms[id]
	if r == nil {
		r = &room{}
		b.rooms[id] = r
	}
	return r
}

// Handler returns the http.Handler for the signaling endpoint (mount at /ws).
func (b *Broker) Handler() http.Handler { return http.HandlerFunc(b.handle) }

func (b *Broker) handle(w http.ResponseWriter, req *http.Request) {
	id := req.URL.Query().Get("id")
	role := req.URL.Query().Get("role")
	token := req.URL.Query().Get("token")
	if id == "" || (role != RoleAgent && role != RolePhone) {
		http.Error(w, "bad params: need id and role=agent|phone", http.StatusBadRequest)
		return
	}
	r := b.getRoom(id)

	if role == RoleAgent {
		if code, msg := b.claim(r, id, token); code != 0 {
			http.Error(w, msg, code)
			return
		}
	}

	c, err := b.up.Upgrade(w, req, nil)
	if err != nil {
		return // Upgrade already wrote the error response
	}
	defer func() { _ = c.Close() }()

	if role == RoleAgent {
		r.setAgent(c)
		defer r.clearAgent(c)
		b.relay(r, c, RoleAgent, id)
		return
	}
	r.setPhone(c)
	defer r.clearPhone(c)
	b.relay(r, c, RolePhone, id)
}

// claim validates and records an agent's claim. It returns (0, "") on success
// or an HTTP status code and message on rejection.
func (b *Broker) claim(r *room, id, token string) (int, string) {
	th := hash(token)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tokenHash == "" {
		r.tokenHash = th
		if b.claims != nil {
			if err := b.claims.Save(id, th); err != nil {
				log.Printf("signal: persist claim %q: %v", id, err)
			}
		}
	} else if !eq(r.tokenHash, th) {
		return http.StatusForbidden, "id taken"
	}
	if r.agent != nil {
		return http.StatusConflict, "agent already connected"
	}
	return 0, ""
}

// relay forwards every message from c to the room's opposite peer until c
// closes. Messages are opaque SDP/ICE JSON; the broker never inspects them.
func (b *Broker) relay(r *room, c *websocket.Conn, role, id string) {
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			return
		}
		target := r.opposite(role)
		if target == nil {
			continue // peer not connected yet; the offerer will retry
		}
		if err := target.WriteMessage(websocket.TextMessage, msg); err != nil {
			log.Printf("signal: forward in room %q: %v", id, err)
		}
	}
}

func (r *room) setAgent(c *websocket.Conn) { r.mu.Lock(); r.agent = c; r.mu.Unlock() }

func (r *room) clearAgent(c *websocket.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agent == c {
		r.agent = nil
	}
}

// setPhone installs c as the room's single phone, closing any prior one.
func (r *room) setPhone(c *websocket.Conn) {
	r.mu.Lock()
	old := r.phone
	r.phone = c
	r.mu.Unlock()
	if old != nil && old != c {
		_ = old.Close()
	}
}

func (r *room) clearPhone(c *websocket.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phone == c {
		r.phone = nil
	}
}

// opposite returns the peer that messages from role should be forwarded to.
func (r *room) opposite(role string) *websocket.Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if role == RoleAgent {
		return r.phone
	}
	return r.agent
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func eq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
