// Package agent is the WebRTC answerer that runs on a NAT'd PC.
//
// It connects OUTBOUND to the signaling broker over a websocket (so it needs no
// inbound ports), claims its ID with a token, and waits for a phone to send an
// SDP offer. For each offer it builds a pion PeerConnection (the answerer),
// accepts the phone-created DataChannel, and bridges every request frame
// arriving on that channel to the in-process agentloop HTTP handler via
// internal/webrtc/bridge. Responses stream back as wire frames with
// backpressure gating on the channel's buffered amount (Phase 4).
//
// Run reconnects with its token on any signaling-socket drop (Phase 5), so a
// laptop sleeping/waking or a flaky network re-establishes the path
// automatically.
//
// # Signaling envelope
//
// Messages exchanged with the phone (relayed verbatim by the broker) are JSON:
//
//	{"kind":"sdp", "sdp": <RTCSessionDescription>}   // offer (in) / answer (out)
//	{"kind":"ice", "ice": <RTCIceCandidateInit>}     // trickled ICE, both ways
//
// The field shapes match the browser's RTCSessionDescription /
// RTCIceCandidateInit so the SPA can pass them through unchanged.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	"github.com/guettli/agentloop/internal/webrtc/bridge"
	"github.com/guettli/agentloop/internal/webrtc/wire"
)

// Signal is the signaling envelope exchanged with the phone via the broker.
type Signal struct {
	Kind string                     `json:"kind"` // "sdp" | "ice"
	SDP  *webrtc.SessionDescription `json:"sdp,omitempty"`
	ICE  *webrtc.ICECandidateInit   `json:"ice,omitempty"`
}

// Defaults for the tunables.
const (
	defaultMaxBuffered    = 1 << 20 // 1 MiB of un-flushed DataChannel data
	defaultRequestTimeout = 30 * time.Second
	reconnectDelay        = 2 * time.Second
)

// Agent answers WebRTC offers for one ID and bridges them to Handler.
type Agent struct {
	// WSURL is the broker websocket endpoint, e.g.
	// "wss://s1.loop.sharedinbox.de/ws" (prod) or "ws://127.0.0.1:8080/ws"
	// (Caddy deferred). The role/id/token query is added by Run.
	WSURL string
	ID    string
	Token string

	// Handler is the unmodified backend exposed to the phone.
	Handler http.Handler

	// ICEServers used for STUN/TURN. Defaults to a public Google STUN server.
	ICEServers []webrtc.ICEServer

	// MaxBuffered gates response sends; 0 uses defaultMaxBuffered.
	MaxBuffered uint64
	// ChunkSize bounds each response-body frame; 0 uses wire.DefaultChunkSize.
	ChunkSize int
	// RequestTimeout bounds one bridged request; 0 uses defaultRequestTimeout.
	RequestTimeout time.Duration

	// Logf logs diagnostics; nil discards.
	Logf func(format string, args ...any)
}

func (a *Agent) logf(format string, args ...any) {
	if a.Logf != nil {
		a.Logf(format, args...)
	}
}

func (a *Agent) iceServers() []webrtc.ICEServer {
	// nil means "use the default STUN server"; a non-nil (possibly empty) slice
	// is honored verbatim, so callers can disable STUN (e.g. loopback tests).
	if a.ICEServers != nil {
		return a.ICEServers
	}
	return []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}}
}

// Run claims the ID and serves offers until ctx is cancelled, reconnecting with
// its token after any signaling-socket failure.
func (a *Agent) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := a.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logf("session ended: %v; reconnecting in %s", err, reconnectDelay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(reconnectDelay):
		}
	}
}

// session runs one signaling-socket lifetime: dial, claim, then handle offers
// and ICE until the socket fails or ctx is cancelled.
func (a *Agent) session(ctx context.Context) error {
	q := url.Values{"role": {signalRoleAgent}, "id": {a.ID}, "token": {a.Token}}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, a.WSURL+"?"+q.Encode(), nil)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial broker: %s: %w", resp.Status, err)
		}
		return fmt.Errorf("dial broker: %w", err)
	}
	a.logf("claimed id %q on %s", a.ID, a.WSURL)

	s := &session{agent: a, ws: conn}
	defer s.close()

	// Closing the socket when ctx is cancelled unblocks the read loop below.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	return s.readLoop(ctx)
}

const signalRoleAgent = "agent"

// session holds one signaling socket and the PeerConnection it negotiates.
type session struct {
	agent *Agent

	wmu sync.Mutex // serializes ws writes (answer + trickled ICE come from different goroutines)
	ws  *websocket.Conn

	pmu sync.Mutex
	pc  *webrtc.PeerConnection
}

func (s *session) close() {
	s.pmu.Lock()
	pc := s.pc
	s.pc = nil
	s.pmu.Unlock()
	if pc != nil {
		_ = pc.Close()
	}
	_ = s.ws.Close()
}

func (s *session) writeSignal(sig Signal) error {
	b, err := json.Marshal(sig)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.ws.WriteMessage(websocket.TextMessage, b)
}

func (s *session) readLoop(ctx context.Context) error {
	for {
		_, data, err := s.ws.ReadMessage()
		if err != nil {
			return err
		}
		var sig Signal
		if err := json.Unmarshal(data, &sig); err != nil {
			s.agent.logf("bad signaling message: %v", err)
			continue
		}
		switch sig.Kind {
		case "sdp":
			if sig.SDP == nil {
				continue
			}
			if err := s.handleOffer(ctx, *sig.SDP); err != nil {
				s.agent.logf("handle offer: %v", err)
			}
		case "ice":
			if sig.ICE == nil {
				continue
			}
			if err := s.addICE(*sig.ICE); err != nil {
				s.agent.logf("add ice: %v", err)
			}
		default:
			s.agent.logf("unknown signaling kind %q", sig.Kind)
		}
	}
}

// handleOffer builds a fresh answerer PeerConnection for the offer, accepts the
// phone's DataChannel, and replies with the answer. A new offer replaces any
// prior PeerConnection (e.g. the phone reconnected).
func (s *session) handleOffer(ctx context.Context, offer webrtc.SessionDescription) error {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: s.agent.iceServers()})
	if err != nil {
		return err
	}

	s.pmu.Lock()
	old := s.pc
	s.pc = pc
	s.pmu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return // gathering complete
		}
		init := c.ToJSON()
		if err := s.writeSignal(Signal{Kind: "ice", ICE: &init}); err != nil {
			s.agent.logf("send ice: %v", err)
		}
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		s.agent.logf("peer connection state: %s", st)
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		s.setupDataChannel(ctx, dc)
	})

	if err := pc.SetRemoteDescription(offer); err != nil {
		return fmt.Errorf("set remote: %w", err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return fmt.Errorf("create answer: %w", err)
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		return fmt.Errorf("set local: %w", err)
	}
	return s.writeSignal(Signal{Kind: "sdp", SDP: pc.LocalDescription()})
}

func (s *session) addICE(init webrtc.ICECandidateInit) error {
	s.pmu.Lock()
	pc := s.pc
	s.pmu.Unlock()
	if pc == nil {
		return fmt.Errorf("ice before offer")
	}
	return pc.AddICECandidate(init)
}

// setupDataChannel wires each incoming request frame to the bridge. Requests are
// handled in their own goroutine so a large response does not block others;
// frames are tagged by request ID so the phone demuxes concurrent exchanges.
func (s *session) setupDataChannel(ctx context.Context, dc *webrtc.DataChannel) {
	sender := newSender(dc, s.agent.maxBuffered())
	br := &bridge.Bridge{
		Handler:   s.agent.Handler,
		ChunkSize: s.agent.ChunkSize,
		Timeout:   s.agent.requestTimeout(),
	}
	dc.OnOpen(func() { s.agent.logf("datachannel %q open", dc.Label()) })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		go func() {
			req, err := wire.Decode(msg.Data)
			if err != nil {
				s.agent.logf("bad request frame: %v", err)
				return
			}
			reqCtx, cancel := context.WithTimeout(ctx, s.agent.requestTimeout())
			defer cancel()
			if err := br.Serve(reqCtx, req, sender.send(reqCtx)); err != nil {
				s.agent.logf("serve req %q: %v", req.ID, err)
			}
		}()
	})
}

func (a *Agent) maxBuffered() uint64 {
	if a.MaxBuffered > 0 {
		return a.MaxBuffered
	}
	return defaultMaxBuffered
}

func (a *Agent) requestTimeout() time.Duration {
	if a.RequestTimeout > 0 {
		return a.RequestTimeout
	}
	return defaultRequestTimeout
}
