package repotrigger

import "testing"

func TestTriggerHashStableAndOrderIndependent(t *testing.T) {
	spec := []byte("job: x")
	a := TriggerHash([]Blob{{"a", "1"}, {"b", "2"}}, spec)
	b := TriggerHash([]Blob{{"b", "2"}, {"a", "1"}}, spec)
	if a != b {
		t.Fatalf("order changed hash: %s != %s", a, b)
	}
	if len(a) != HashLen {
		t.Fatalf("hash len = %d want %d", len(a), HashLen)
	}
}

func TestTriggerHashSensitivity(t *testing.T) {
	spec := []byte("job: x")
	base := TriggerHash([]Blob{{"dns/zone", "sha1"}}, spec)

	// changed blob SHA (file content changed) -> new hash
	if TriggerHash([]Blob{{"dns/zone", "sha2"}}, spec) == base {
		t.Error("blob SHA change did not alter hash")
	}
	// changed spec (job command changed) -> new hash
	if TriggerHash([]Blob{{"dns/zone", "sha1"}}, []byte("job: y")) == base {
		t.Error("spec change did not alter hash")
	}
	// deletion (empty set) -> different hash
	if TriggerHash(nil, spec) == base {
		t.Error("deletion did not alter hash")
	}
}

func TestTriggerHashBoundaryCollisionSafe(t *testing.T) {
	// {path:"ab", sha:""} vs {path:"a", sha:"b"} must not collide.
	h1 := TriggerHash([]Blob{{"ab", ""}}, nil)
	h2 := TriggerHash([]Blob{{"a", "b"}}, nil)
	if h1 == h2 {
		t.Fatal("path/sha boundary collision")
	}
}

func TestApprovalHash(t *testing.T) {
	a := ApprovalHash([]byte("name: dns\n"))
	b := ApprovalHash([]byte("name: dns\n"))
	c := ApprovalHash([]byte("name: dns2\n"))
	if a != b {
		t.Fatal("approval hash not stable")
	}
	if a == c {
		t.Fatal("approval hash not sensitive to content")
	}
	if len(a) != HashLen {
		t.Fatalf("approval hash len = %d", len(a))
	}
}
