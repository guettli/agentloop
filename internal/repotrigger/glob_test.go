package repotrigger

import "testing"

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"dns/**", "dns/zone.txt", true},
		{"dns/**", "dns/sub/zone.txt", true},
		{"dns/**", "dns", true}, // ** matches zero following segments (doublestar)
		{"dns/**", "other/zone.txt", false},
		{"**", "a/b/c", true},
		{"**/zone.txt", "dns/sub/zone.txt", true},
		{"**/zone.txt", "zone.txt", true},
		{"dns/*.txt", "dns/zone.txt", true},
		{"dns/*.txt", "dns/sub/zone.txt", false}, // * does not cross /
		{"dns/*/zone.txt", "dns/sub/zone.txt", true},
		{"dns/zone.???", "dns/zone.txt", true},
		{"dns/zone.???", "dns/zone.md", false},
		{"main", "main", true},
		{"main", "feature", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/y/c", false},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.name); got != c.want {
			t.Errorf("Match(%q,%q)=%v want %v", c.pattern, c.name, got, c.want)
		}
	}
}

func TestMatchBlobs(t *testing.T) {
	blobs := []Blob{
		{Path: "dns/zone.txt", SHA: "a"},
		{Path: "src/main.go", SHA: "b"},
		{Path: "dns/sub/x.txt", SHA: "c"},
	}
	got := MatchBlobs([]string{"dns/**"}, blobs)
	if len(got) != 2 || got[0].Path != "dns/zone.txt" || got[1].Path != "dns/sub/x.txt" {
		t.Fatalf("MatchBlobs = %+v", got)
	}
}
