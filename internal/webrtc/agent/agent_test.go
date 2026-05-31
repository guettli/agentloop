package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	"github.com/guettli/agentloop/internal/webrtc/signal"
	"github.com/guettli/agentloop/internal/webrtc/wire"
)

// brokerURL starts the signaling broker and returns its ws /ws base URL.
func brokerURL(t *testing.T) string {
	t.Helper()
	b, err := signal.New(nil)
	if err != nil {
		t.Fatalf("broker: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/ws", b.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	u.Scheme = "ws"
	return u.String() + "/ws"
}

// phone is a minimal pion offerer that drives one DataChannel through the broker
// — the Go stand-in for the SPA shell.
type phone struct {
	pc  *webrtc.PeerConnection
	dc  *webrtc.DataChannel
	ws  *websocket.Conn
	wmu sync.Mutex

	mu     sync.Mutex
	byID   map[string]*pending
	opened chan struct{}
}

type pending struct {
	status int
	body   []byte
	done   chan struct{}
}

func newPhone(t *testing.T, wsURL, id string) *phone {
	t.Helper()
	q := url.Values{"role": {"phone"}, "id": {id}}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL+"?"+q.Encode(), nil)
	if err != nil {
		t.Fatalf("phone dial: %v", err)
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("phone pc: %v", err)
	}
	p := &phone{pc: pc, ws: ws, byID: map[string]*pending{}, opened: make(chan struct{})}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		init := c.ToJSON()
		p.writeSignal(Signal{Kind: "ice", ICE: &init})
	})

	dc, err := pc.CreateDataChannel("rpc", nil)
	if err != nil {
		t.Fatalf("phone dc: %v", err)
	}
	p.dc = dc
	dc.OnOpen(func() { close(p.opened) })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) { p.onFrame(t, msg.Data) })

	go p.readSignals(t)

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("offer: %v", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatalf("set local: %v", err)
	}
	p.writeSignal(Signal{Kind: "sdp", SDP: pc.LocalDescription()})
	return p
}

func (p *phone) writeSignal(sig Signal) {
	b, _ := json.Marshal(sig)
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_ = p.ws.WriteMessage(websocket.TextMessage, b)
}

func (p *phone) readSignals(t *testing.T) {
	for {
		_, data, err := p.ws.ReadMessage()
		if err != nil {
			return
		}
		var sig Signal
		if err := json.Unmarshal(data, &sig); err != nil {
			continue
		}
		switch sig.Kind {
		case "sdp":
			if sig.SDP != nil {
				_ = p.pc.SetRemoteDescription(*sig.SDP)
			}
		case "ice":
			if sig.ICE != nil {
				_ = p.pc.AddICECandidate(*sig.ICE)
			}
		}
	}
}

func (p *phone) onFrame(t *testing.T, data []byte) {
	f, err := wire.Decode(data)
	if err != nil {
		t.Errorf("phone decode: %v", err)
		return
	}
	p.mu.Lock()
	pend := p.byID[f.ID]
	p.mu.Unlock()
	if pend == nil {
		return
	}
	switch f.Type {
	case wire.TypeHead:
		pend.status = f.Status
	case wire.TypeChunk:
		raw, _ := wire.DecodeBytes(f.Data)
		pend.body = append(pend.body, raw...)
	case wire.TypeEnd:
		close(pend.done)
	case wire.TypeErr:
		msg, _ := wire.DecodeBytes(f.Data)
		pend.status = -1
		pend.body = msg
		close(pend.done)
	}
}

// rpc sends one request frame and waits for the reassembled response.
func (p *phone) rpc(t *testing.T, id, method, path string) (int, []byte) {
	t.Helper()
	pend := &pending{done: make(chan struct{})}
	p.mu.Lock()
	p.byID[id] = pend
	p.mu.Unlock()

	f := wire.Frame{Type: wire.TypeReq, ID: id, Method: method, Path: path}
	b, _ := f.Encode()
	if err := p.dc.SendText(string(b)); err != nil {
		t.Fatalf("phone send: %v", err)
	}
	select {
	case <-pend.done:
		return pend.status, pend.body
	case <-time.After(10 * time.Second):
		t.Fatalf("rpc %q timed out", id)
		return 0, nil
	}
}

func (p *phone) waitOpen(t *testing.T) {
	t.Helper()
	select {
	case <-p.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("datachannel never opened")
	}
}

// startAgent runs an Agent against the broker with STUN disabled (loopback).
func startAgent(t *testing.T, wsURL, id string, h http.Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a := &Agent{
		WSURL:      wsURL,
		ID:         id,
		Token:      "secret",
		Handler:    h,
		ICEServers: []webrtc.ICEServer{}, // no STUN: loopback host candidates only
		Logf:       t.Logf,
	}
	go func() { _ = a.Run(ctx) }()
}

func TestEndToEndRPC(t *testing.T) {
	wsURL := brokerURL(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Method", r.Method)
		_, _ = fmt.Fprintf(w, "hello %s", r.URL.Path)
	})
	startAgent(t, wsURL, "s1", h)

	p := newPhone(t, wsURL, "s1")
	p.waitOpen(t)

	status, body := p.rpc(t, "r1", "GET", "/world")
	if status != 200 || string(body) != "hello /world" {
		t.Fatalf("got %d %q", status, body)
	}
}

func TestEndToEndLargeChunkedResponse(t *testing.T) {
	wsURL := brokerURL(t)
	payload := bytes.Repeat([]byte("ABCD"), 200*1024) // 800 KiB, many chunks
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	})
	startAgent(t, wsURL, "s2", h)

	p := newPhone(t, wsURL, "s2")
	p.waitOpen(t)

	status, body := p.rpc(t, "big", "GET", "/big")
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("body mismatch: got %d want %d bytes", len(body), len(payload))
	}
}
