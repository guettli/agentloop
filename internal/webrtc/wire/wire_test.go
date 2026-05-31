package wire

import (
	"bytes"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	in := Frame{
		Type:   TypeReq,
		ID:     "abc",
		Method: "POST",
		Path:   "/api/status?x=1",
		Header: map[string][]string{"Content-Type": {"application/json"}},
		Data:   EncodeBytes([]byte("hello body")),
	}
	b, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	out, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if out.Type != in.Type || out.ID != in.ID || out.Method != in.Method || out.Path != in.Path {
		t.Fatalf("scalar mismatch: %+v != %+v", out, in)
	}
	if got := out.Header["Content-Type"]; len(got) != 1 || got[0] != "application/json" {
		t.Fatalf("header mismatch: %v", out.Header)
	}
	body, err := DecodeBytes(out.Data)
	if err != nil || string(body) != "hello body" {
		t.Fatalf("body = %q, %v", body, err)
	}
}

func TestDecodeRejectsEmptyType(t *testing.T) {
	if _, err := Decode([]byte(`{"id":"x"}`)); err == nil {
		t.Fatal("expected error for empty frame type")
	}
	if _, err := Decode([]byte(`not json`)); err == nil {
		t.Fatal("expected error for invalid json")
	}
}

func TestSplitBody(t *testing.T) {
	if got := SplitBody(nil, 4); got != nil {
		t.Fatalf("empty body should yield no chunks, got %v", got)
	}
	data := []byte("0123456789") // 10 bytes
	chunks := SplitBody(data, 4)
	if len(chunks) != 3 {
		t.Fatalf("want 3 chunks, got %d", len(chunks))
	}
	var reassembled []byte
	for _, c := range chunks {
		if len(c) > 4 {
			t.Fatalf("chunk too large: %d", len(c))
		}
		reassembled = append(reassembled, c...)
	}
	if !bytes.Equal(reassembled, data) {
		t.Fatalf("reassembled %q != %q", reassembled, data)
	}
}

func TestSplitBodyExactMultiple(t *testing.T) {
	chunks := SplitBody([]byte("12345678"), 4)
	if len(chunks) != 2 {
		t.Fatalf("want 2 chunks, got %d", len(chunks))
	}
}
