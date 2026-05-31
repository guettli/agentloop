package bridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/guettli/agentloop/internal/webrtc/wire"
)

// collect runs the bridge for one request frame and returns the emitted frames.
func collect(t *testing.T, b *Bridge, req wire.Frame) []wire.Frame {
	t.Helper()
	var frames []wire.Frame
	if err := b.Serve(context.Background(), req, func(f wire.Frame) error {
		frames = append(frames, f)
		return nil
	}); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return frames
}

// reassemble turns head+chunk*+end frames into status and body.
func reassemble(t *testing.T, frames []wire.Frame) (int, []byte) {
	t.Helper()
	status := 0
	var body []byte
	for _, f := range frames {
		switch f.Type {
		case wire.TypeHead:
			status = f.Status
		case wire.TypeChunk:
			raw, err := wire.DecodeBytes(f.Data)
			if err != nil {
				t.Fatalf("decode chunk: %v", err)
			}
			body = append(body, raw...)
		case wire.TypeEnd:
		default:
			t.Fatalf("unexpected frame type %q", f.Type)
		}
	}
	return status, body
}

func TestServeSmallResponse(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Echo", r.URL.Path)
		_, _ = fmt.Fprintf(w, "ok %s", r.Method)
	})
	b := &Bridge{Handler: h}
	frames := collect(t, b, wire.Frame{Type: wire.TypeReq, ID: "1", Method: "GET", Path: "/hi"})

	if frames[0].Type != wire.TypeHead || frames[0].Status != 200 {
		t.Fatalf("head frame = %+v", frames[0])
	}
	if got := frames[0].Header["X-Echo"]; len(got) != 1 || got[0] != "/hi" {
		t.Fatalf("echo header = %v", frames[0].Header)
	}
	if frames[len(frames)-1].Type != wire.TypeEnd {
		t.Fatalf("last frame = %+v", frames[len(frames)-1])
	}
	status, body := reassemble(t, frames)
	if status != 200 || string(body) != "ok GET" {
		t.Fatalf("got %d %q", status, body)
	}
}

func TestServeChunksLargeResponse(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 50*1024) // 50 KiB
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	})
	b := &Bridge{Handler: h, ChunkSize: 16 * 1024}
	frames := collect(t, b, wire.Frame{Type: wire.TypeReq, ID: "1", Method: "GET", Path: "/big"})

	chunks := 0
	for _, f := range frames {
		if f.Type == wire.TypeChunk {
			chunks++
		}
	}
	if chunks != 4 { // ceil(50/16)
		t.Fatalf("want 4 chunks, got %d", chunks)
	}
	_, body := reassemble(t, frames)
	if !bytes.Equal(body, payload) {
		t.Fatalf("body mismatch: got %d bytes", len(body))
	}
}

func TestServeRequestBodyReachesHandler(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		_, _ = w.Write(got)
	})
	b := &Bridge{Handler: h}
	frames := collect(t, b, wire.Frame{
		Type:   wire.TypeReq,
		ID:     "1",
		Method: "POST",
		Path:   "/echo",
		Data:   wire.EncodeBytes([]byte("payload-123")),
	})
	_, body := reassemble(t, frames)
	if string(body) != "payload-123" {
		t.Fatalf("echoed %q", body)
	}
}

func TestServeNonReqFrameYieldsErr(t *testing.T) {
	b := &Bridge{Handler: http.NotFoundHandler()}
	frames := collect(t, b, wire.Frame{Type: wire.TypeChunk, ID: "1"})
	if len(frames) != 1 || frames[0].Type != wire.TypeErr {
		t.Fatalf("want single err frame, got %+v", frames)
	}
}
