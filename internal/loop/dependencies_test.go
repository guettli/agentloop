package loop

import (
	"context"
	"reflect"
	"testing"
)

func TestParseDependencies(t *testing.T) {
	cases := []struct {
		name string
		body string
		self int
		want []int
	}{
		{
			name: "none",
			body: "Feature foo does bar.",
			want: nil,
		},
		{
			name: "single line with hash",
			body: "Title.\n\nDepends on #42\n",
			want: []int{42},
		},
		{
			name: "explicit colon",
			body: "Depends on: #7",
			want: []int{7},
		},
		{
			name: "multiple refs comma separated",
			body: "Depends on #1, #2, #3",
			want: []int{1, 2, 3},
		},
		{
			name: "multiple lines",
			body: "Depends on #5\nDepends on #6\n",
			want: []int{5, 6},
		},
		{
			name: "case insensitive",
			body: "DEPENDS ON #11\ndepends on #12",
			want: []int{11, 12},
		},
		{
			name: "deduped and sorted",
			body: "Depends on #9, #3\nDepends on #3",
			want: []int{3, 9},
		},
		{
			name: "self reference filtered",
			body: "Depends on #5, #6",
			self: 5,
			want: []int{6},
		},
		{
			name: "casual mention is ignored",
			body: "This depends on what we discussed in #42.",
			want: nil,
		},
		{
			name: "leading whitespace tolerated",
			body: "  Depends on #99",
			want: []int{99},
		},
		{
			name: "no number on line ignored",
			body: "Depends on the wind\nDepends on #5",
			want: []int{5},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDependencies(tc.body, tc.self)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseDependencies(%q, %d) = %v, want %v", tc.body, tc.self, got, tc.want)
			}
		})
	}
}

func TestRunWaitsForOpenDependency(t *testing.T) {
	f := newFake()
	// Issue 1 is the dependency, still open (no loop/* label needed: a
	// referenced issue does not have to be managed by agentloop).
	f.add(1, "guettli", "open")
	// Issue 2 declares it depends on issue 1.
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Feature\n\nDepends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan") {
		t.Fatalf("issue 2 should still carry InputLabel while waiting: %v", got)
	}
	if contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 2 should not have started yet: %v", got)
	}
}

func TestRunStartsWhenDependencyClosed(t *testing.T) {
	f := newFake()
	// Issue 1 is closed (e.g. its PR was merged).
	f.add(1, "guettli", "closed")
	// Issue 2 declares it depends on issue 1.
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Feature\n\nDepends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan") {
		t.Fatalf("issue 2 should have started after dependency closed: %v", got)
	}
}

func TestRunWaitsWhenDependencyMissing(t *testing.T) {
	f := newFake()
	// Issue 1 is referenced but does not exist (user typo).
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Depends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 2 should keep waiting when dependency is unreachable: %v", got)
	}
}

func TestRunWaitsForAnyOpenDependency(t *testing.T) {
	f := newFake()
	// One dependency closed, one still open: should wait.
	f.add(1, "guettli", "closed")
	f.add(2, "guettli", "open")
	f.add(3, "guettli", "open", "loop/plan")
	f.issues[3].Body = "Depends on #1, #2"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 3)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 3 should wait while #2 still open: %v", got)
	}
}
