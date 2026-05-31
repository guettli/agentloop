// Package bridge executes request frames against an in-process http.Handler and
// emits the response as a sequence of wire frames.
//
// The agent (internal/webrtc/agent) wires this between the DataChannel and the
// unmodified agentloop HTTP handler: a "req" frame arriving from the phone is
// replayed against the handler via httptest.ResponseRecorder (zero sockets,
// Phase 3), and the recorded response is streamed back as head + chunk* + end
// frames (Phase 4). No real listener is involved.
package bridge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/webrtc/wire"
)

// Bridge replays request frames against Handler.
type Bridge struct {
	// Handler is the unmodified backend being exposed.
	Handler http.Handler
	// ChunkSize bounds each response-body chunk frame; 0 uses wire.DefaultChunkSize.
	ChunkSize int
	// Timeout bounds a single request's handling; 0 means no timeout.
	Timeout time.Duration
}

// Serve executes one request frame and calls send for each response frame in
// order: head, then zero or more chunk frames, then end. On a failure that
// happens before any response frame is sent, it sends a single err frame
// instead. A send that returns an error aborts and is returned to the caller.
func (b *Bridge) Serve(ctx context.Context, req wire.Frame, send func(wire.Frame) error) error {
	if req.Type != wire.TypeReq {
		return send(errFrame(req.ID, fmt.Sprintf("expected req frame, got %q", req.Type)))
	}

	rec, err := b.record(ctx, req)
	if err != nil {
		return send(errFrame(req.ID, err.Error()))
	}

	res := rec.Result()
	defer func() { _ = res.Body.Close() }()

	if err := send(wire.Frame{
		Type:   wire.TypeHead,
		ID:     req.ID,
		Status: res.StatusCode,
		Header: res.Header,
	}); err != nil {
		return err
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		// Headers already went out, so we cannot switch to an err frame; signal
		// truncation by ending early. The reader sees a short body.
		return send(wire.Frame{Type: wire.TypeEnd, ID: req.ID})
	}

	for i, chunk := range wire.SplitBody(body, b.chunkSize()) {
		if err := send(wire.Frame{
			Type: wire.TypeChunk,
			ID:   req.ID,
			Seq:  i,
			Data: wire.EncodeBytes(chunk),
		}); err != nil {
			return err
		}
	}

	return send(wire.Frame{Type: wire.TypeEnd, ID: req.ID})
}

// record builds an *http.Request from the frame and serves it into a recorder.
func (b *Bridge) record(ctx context.Context, req wire.Frame) (*httptest.ResponseRecorder, error) {
	if b.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.Timeout)
		defer cancel()
	}

	var body io.Reader = http.NoBody
	if req.Data != "" {
		raw, err := wire.DecodeBytes(req.Data)
		if err != nil {
			return nil, fmt.Errorf("bad request body: %w", err)
		}
		body = strings.NewReader(string(raw))
	}

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, req.Path, body)
	if err != nil {
		return nil, fmt.Errorf("bad request: %w", err)
	}
	for k, vs := range req.Header {
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}

	rec := httptest.NewRecorder()
	b.Handler.ServeHTTP(rec, httpReq)
	return rec, nil
}

func (b *Bridge) chunkSize() int {
	if b.ChunkSize > 0 {
		return b.ChunkSize
	}
	return wire.DefaultChunkSize
}

func errFrame(id, msg string) wire.Frame {
	return wire.Frame{Type: wire.TypeErr, ID: id, Data: wire.EncodeBytes([]byte(msg))}
}
