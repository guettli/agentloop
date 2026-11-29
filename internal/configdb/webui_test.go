package configdb

import (
	"path/filepath"
	"testing"
)

func TestWebUIObjects(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, ok, err := s.WebUIGet("users", "alice"); err != nil || ok {
		t.Fatalf("Get(missing) = %v, %v", ok, err)
	}
	for _, kv := range [][2]string{{"b", `{"n":2}`}, {"a", `{"n":1}`}} {
		if err := s.WebUIPut("users", kv[0], []byte(kv[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WebUIPut("users", "a", []byte(`{"n":3}`)); err != nil { // replace
		t.Fatal(err)
	}
	if err := s.WebUIPut("tokens", "a", []byte(`{}`)); err != nil { // other kind, same key
		t.Fatal(err)
	}
	if b, ok, err := s.WebUIGet("users", "a"); err != nil || !ok || string(b) != `{"n":3}` {
		t.Fatalf("Get = %s %v %v", b, ok, err)
	}
	objs, err := s.WebUIList("users")
	if err != nil || len(objs) != 2 || objs[0].Key != "a" || objs[1].Key != "b" {
		t.Fatalf("List = %+v %v", objs, err)
	}
	if ok, err := s.WebUIDelete("users", "a"); err != nil || !ok {
		t.Fatalf("Delete = %v %v", ok, err)
	}
	if ok, err := s.WebUIDelete("users", "a"); err != nil || ok {
		t.Fatalf("Delete twice = %v %v", ok, err)
	}
	if _, ok, _ := s.WebUIGet("tokens", "a"); !ok {
		t.Fatal("Delete crossed kinds")
	}
}
