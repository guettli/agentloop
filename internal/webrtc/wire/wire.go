// Package wire defines the application protocol spoken over the WebRTC
// DataChannel between a phone (the SPA shell) and an agent.
//
// The signaling broker (see internal/webrtc/signal) only ever forwards opaque
// SDP/ICE blobs; once the DataChannel is open the two peers talk this protocol
// directly, peer-to-peer, and the broker never sees these bytes.
//
// Every message is a single JSON object (a Frame) sent as a DataChannel text
// message. Using JSON text frames (rather than a binary framing) keeps the
// browser side trivial to parse and the Go side trivial to test; binary
// payloads ride along base64-encoded in the Data field.
//
// One HTTP exchange is a sequence of frames sharing the same ID:
//
//	phone -> agent:  {t:"req",   id, m, p, h, d}              (request, body in d)
//	agent -> phone:  {t:"head",  id, s, h}                    (response status+headers)
//	agent -> phone:  {t:"chunk", id, q, d}    (zero or more, body split into chunks)
//	agent -> phone:  {t:"end",   id}                          (response complete)
//	agent -> phone:  {t:"err",   id, d}                       (bridge failed; d=message)
//
// Splitting the response body into chunks (Phase 4) lets responses larger than
// a single DataChannel message work, and lets the sender gate on buffered
// amount for backpressure. Requests carry their (small) body in the single req
// frame.
package wire

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// Frame types.
const (
	TypeReq   = "req"   // phone -> agent: an HTTP request
	TypeHead  = "head"  // agent -> phone: response status + headers
	TypeChunk = "chunk" // agent -> phone: one slice of the response body
	TypeEnd   = "end"   // agent -> phone: response body complete
	TypeErr   = "err"   // agent -> phone: bridge error (d holds the message)
)

// DefaultChunkSize is the response-body slice size (before base64). 16 KiB sits
// comfortably under the DataChannel message size limit while keeping the base64
// overhead and per-frame JSON cost small.
const DefaultChunkSize = 16 * 1024

// Frame is one message on the DataChannel. Fields are tagged with short names
// to keep frames compact; omitempty keeps each frame to only what it needs.
type Frame struct {
	Type   string              `json:"t"`
	ID     string              `json:"id"`
	Method string              `json:"m,omitempty"`
	Path   string              `json:"p,omitempty"`
	Header map[string][]string `json:"h,omitempty"`
	Status int                 `json:"s,omitempty"`
	Seq    int                 `json:"q,omitempty"`
	// Data is base64 of the raw bytes (request body for req, body slice for
	// chunk) or, for err, the UTF-8 error message base64-encoded.
	Data string `json:"d,omitempty"`
}

// Encode marshals the frame to its DataChannel wire bytes.
func (f Frame) Encode() ([]byte, error) {
	return json.Marshal(f)
}

// Decode parses one DataChannel message into a Frame.
func Decode(b []byte) (Frame, error) {
	var f Frame
	if err := json.Unmarshal(b, &f); err != nil {
		return Frame{}, fmt.Errorf("wire: decode: %w", err)
	}
	if f.Type == "" {
		return Frame{}, fmt.Errorf("wire: decode: empty frame type")
	}
	return f, nil
}

// EncodeBytes base64-encodes raw bytes for the Data field.
func EncodeBytes(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// DecodeBytes reverses EncodeBytes.
func DecodeBytes(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("wire: decode data: %w", err)
	}
	return b, nil
}

// SplitBody slices data into chunks of at most chunkSize bytes, preserving
// order. A zero-length body yields no chunks (the head+end frames alone signal
// an empty body). chunkSize must be positive.
func SplitBody(data []byte, chunkSize int) [][]byte {
	if chunkSize <= 0 {
		panic("wire: chunkSize must be positive")
	}
	if len(data) == 0 {
		return nil
	}
	chunks := make([][]byte, 0, (len(data)+chunkSize-1)/chunkSize)
	for len(data) > 0 {
		n := chunkSize
		if n > len(data) {
			n = len(data)
		}
		chunks = append(chunks, data[:n])
		data = data[n:]
	}
	return chunks
}
