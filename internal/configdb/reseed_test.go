package configdb

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

// TestReseedRefreshesStaleBuiltin covers the core #1029 fix: a builtin=1 prompt
// whose stored body / routes / questionsLabel predate the embedded defaults is
// rewritten from the binary, and a second pass is a silent no-op.
func TestReseedRefreshesStaleBuiltin(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	plan, code := loadDefaults(t)
	repo := builtinRepo("stale")
	// Simulate a repo seeded before #904/#1008/#1002: an empty questions
	// label, a stale plan body, and a code prompt missing the no-change route.
	// The other built-ins stay current so this exercises the refresh pass in
	// isolation (no insert-missing changes mixed in).
	repo.Prompts[0] = stalePlan(plan)
	repo.Prompts[1] = stripRoutes(code)
	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	changes, err := s.ReseedBuiltinPrompts(ctx)
	if err != nil {
		t.Fatalf("ReseedBuiltinPrompts: %v", err)
	}
	if len(changes) != 2 {
		t.Fatalf("expected 2 changes (plan, code), got %d: %+v", len(changes), changes)
	}
	byPrompt := map[string][]string{}
	for _, c := range changes {
		if c.Repo != "stale" {
			t.Errorf("change for unexpected repo %q", c.Repo)
		}
		byPrompt[c.Prompt] = c.Fields
	}
	if got := byPrompt["plan"]; !equalStrings(got, []string{"body", "questionsLabel"}) {
		t.Errorf("plan fields = %v, want [body questionsLabel]", got)
	}
	if got := byPrompt["code"]; !equalStrings(got, []string{"routes"}) {
		t.Errorf("code fields = %v, want [routes]", got)
	}

	got, err := s.LoadOne(ctx, "stale")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	gotPlan := promptByName(t, got, "plan")
	if gotPlan.Body != plan.Body {
		t.Errorf("plan body not refreshed:\nwant %q\ngot  %q", plan.Body, gotPlan.Body)
	}
	if gotPlan.QuestionsLabel != plan.QuestionsLabel {
		t.Errorf("plan questionsLabel = %q, want %q", gotPlan.QuestionsLabel, plan.QuestionsLabel)
	}
	gotCode := promptByName(t, got, "code")
	if !routesEqual(gotCode.Routes, code.Routes) {
		t.Errorf("code routes not restored: got %v, want %v", gotCode.Routes, code.Routes)
	}

	// Second pass: everything is now in sync, so no writes and no changes.
	again, err := s.ReseedBuiltinPrompts(ctx)
	if err != nil {
		t.Fatalf("ReseedBuiltinPrompts (second pass): %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second pass reported changes on an in-sync store: %+v", again)
	}
}

// TestReseedAddsMissingBuiltin covers the insert-missing pass: a repo seeded by
// an older binary that predates a built-in (here: everything except plan/code
// is stripped, standing in for a repo created before monitoring-report/triage
// shipped) has those defaults inserted whole, flagged Added, and a second pass
// is a silent no-op.
func TestReseedAddsMissingBuiltin(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	repo := builtinRepo("old")
	// Keep only plan and code — the built-ins an early repo would have had.
	repo.Prompts = repo.Prompts[:2]
	repo.Builtin = map[string]bool{"plan": true, "code": true}
	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	changes, err := s.ReseedBuiltinPrompts(ctx)
	if err != nil {
		t.Fatalf("ReseedBuiltinPrompts: %v", err)
	}

	// Every default beyond plan/code should have been added, in DefaultNames order.
	var wantAdded []string
	for _, n := range config.DefaultNames {
		if n != "plan" && n != "code" {
			wantAdded = append(wantAdded, n)
		}
	}
	var gotAdded []string
	for _, c := range changes {
		if !c.Added {
			t.Errorf("unexpected refresh change on a fresh repo: %+v", c)
			continue
		}
		if c.Repo != "old" {
			t.Errorf("change for unexpected repo %q", c.Repo)
		}
		gotAdded = append(gotAdded, c.Prompt)
	}
	if !equalStrings(gotAdded, wantAdded) {
		t.Fatalf("added prompts = %v, want %v", gotAdded, wantAdded)
	}

	// The inserted prompt is a complete, loadable built-in: labels, routes and
	// body all come from the embedded default.
	got, err := s.LoadOne(ctx, "old")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	triage := promptByName(t, got, "triage")
	base, err := config.LoadDefaultPrompt("triage")
	if err != nil {
		t.Fatal(err)
	}
	if triage.InputLabel != base.InputLabel || triage.Body != base.Body || !routesEqual(triage.Routes, base.Routes) {
		t.Errorf("inserted triage prompt does not match the embedded default")
	}
	// The triage prompt declares `later` as a parking label (issue #1128); it
	// must survive the insert or the reloaded prompt fails validation on its
	// `backlog: later` route.
	if !stringsEqual(triage.ParkingLabels, base.ParkingLabels) {
		t.Errorf("inserted triage parkingLabels = %v, want %v", triage.ParkingLabels, base.ParkingLabels)
	}
	if !got.Builtin["triage"] {
		t.Errorf("inserted triage prompt should be flagged builtin=1")
	}

	// Second pass: everything is present and in sync, so no writes and no changes.
	again, err := s.ReseedBuiltinPrompts(ctx)
	if err != nil {
		t.Fatalf("ReseedBuiltinPrompts (second pass): %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second pass reported changes on an in-sync store: %+v", again)
	}
}

// TestReseedNoopWhenInSync verifies a store already carrying the current
// defaults is left untouched.
func TestReseedNoopWhenInSync(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	if err := s.UpsertRepo(ctx, builtinRepo("fresh")); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	changes, err := s.ReseedBuiltinPrompts(ctx)
	if err != nil {
		t.Fatalf("ReseedBuiltinPrompts: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("in-sync store reported changes: %+v", changes)
	}
}

// TestReseedLeavesUserEditedPromptUntouched pins the safety invariant: a
// builtin=0 row (a user override) is never refreshed even when its body drifts
// from the embedded default.
func TestReseedLeavesUserEditedPromptUntouched(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	_, code := loadDefaults(t)
	repo := builtinRepo("mixed")
	// Keep every built-in present and in sync EXCEPT code, which becomes a user
	// override (builtin=0) with a custom body. With nothing missing, the
	// insert-missing pass adds nothing, so the only thing that could change is
	// the code body — and it must not.
	userCode := *code
	userCode.Body = "# Custom code prompt\n\nUser wrote this."
	repo.Prompts[1] = &userCode // index 1 is code in DefaultNames order
	repo.Builtin["code"] = false
	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	changes, err := s.ReseedBuiltinPrompts(ctx)
	if err != nil {
		t.Fatalf("ReseedBuiltinPrompts: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("reseed touched a non-builtin store: %+v", changes)
	}
	got, err := s.LoadOne(ctx, "mixed")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if body := promptByName(t, got, "code").Body; body != userCode.Body {
		t.Errorf("user-edited code body was overwritten: got %q", body)
	}
}

// TestRoundTripQuestionsLabel pins that the schema-v4 questions_label column is
// persisted and read back (issue #1029).
func TestRoundTripQuestionsLabel(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()

	repo := minimalRepo("with-questions")
	repo.Prompts[0].QuestionsLabel = "loop/plan-questions"
	if err := s.UpsertRepo(ctx, repo); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	got, err := s.LoadOne(ctx, "with-questions")
	if err != nil {
		t.Fatalf("LoadOne: %v", err)
	}
	if got.Prompts[0].QuestionsLabel != "loop/plan-questions" {
		t.Errorf("QuestionsLabel = %q, want loop/plan-questions", got.Prompts[0].QuestionsLabel)
	}
}

func loadDefaults(t *testing.T) (plan, code *config.Prompt) {
	t.Helper()
	plan, err := config.LoadDefaultPrompt("plan")
	if err != nil {
		t.Fatalf("LoadDefaultPrompt(plan): %v", err)
	}
	code, err = config.LoadDefaultPrompt("code")
	if err != nil {
		t.Fatalf("LoadDefaultPrompt(code): %v", err)
	}
	return plan, code
}

// builtinRepo assembles a repo whose prompts are the genuine embedded defaults
// (every name in config.DefaultNames), flagged builtin=1 exactly as apiv1_repos
// seeds them at creation. Seeding the full default set — not just plan/code —
// keeps "in sync" meaning "carries every current built-in", so the reseed
// insert-missing pass has nothing to add for a freshly-seeded repo.
func builtinRepo(name string) *config.Repo {
	prompts := make([]*config.Prompt, 0, len(config.DefaultNames))
	builtin := make(map[string]bool, len(config.DefaultNames))
	for _, n := range config.DefaultNames {
		p, _ := config.LoadDefaultPrompt(n)
		prompts = append(prompts, p)
		builtin[n] = true
	}
	return &config.Repo{
		Name: name,
		Dir:  "/tmp/" + name,
		Config: &config.Config{
			RepoURL:          "https://github.com/guettli/agentloop",
			Usernames:        []string{"guettli"},
			HeadBranch:       config.DefaultHeadBranch,
			RateLimitWindow:  config.DefaultRateLimitWindow,
			RateLimitMax:     config.DefaultRateLimitMax,
			DefaultPrompts:   true,
			IdleAlertWindow:  config.DefaultIdleAlertWindow,
			StuckAlertWindow: config.DefaultStuckAlertWindow,
		},
		Prompts: prompts,
		Builtin: builtin,
	}
}

// stalePlan returns a copy of the plan prompt with a pre-#904/#1008 body and no
// questions label — a row seeded by an older binary.
func stalePlan(plan *config.Prompt) *config.Prompt {
	p := *plan
	p.Body = "# Old plan prompt\n\nThis predates the questions split."
	p.QuestionsLabel = ""
	return &p
}

// stripRoutes returns a copy of p with an empty route set — a code row seeded
// before the #1002 no-change route existed.
func stripRoutes(p *config.Prompt) *config.Prompt {
	c := *p
	c.Routes = nil
	return &c
}

func promptByName(t *testing.T, repo *config.Repo, name string) *config.Prompt {
	t.Helper()
	for _, p := range repo.Prompts {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("prompt %q not found in repo %q", name, repo.Name)
	return nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A built-in whose routes name another prompt's labels must not be inserted
// into a repo that lacks them: the row would make Repo.Validate fail forever,
// and LoadAll aborts on the first invalid repo — so one such repo would take
// config load down for the whole daemon (issue #1373).
func TestReseedSkipsBuiltinThatWouldInvalidateRepo(t *testing.T) {
	repo := &config.Repo{
		Name:   "renamed",
		Config: &config.Config{RepoURL: "https://github.com/guettli/agentloop", Usernames: []string{"guettli"}},
		Prompts: []*config.Prompt{{
			Name:           "code",
			InputLabel:     "loop/implement",
			InProcessLabel: "loop/implement-in-process",
			OutputLabel:    "loop/implement-done",
			Body:           "code",
		}},
		Builtin: map[string]bool{},
	}
	routed := &config.Prompt{
		Name:           "review",
		InputLabel:     "loop/review",
		InProcessLabel: "loop/review-in-process",
		OutputLabel:    "loop/review-done",
		Routes:         map[string]string{"approve": "loop/code-done"},
		Body:           "review",
	}
	if insertKeepsRepoValid(repo, routed) {
		t.Fatal("insert must be rejected: loop/code-done is not a label in this repo")
	}
	if len(repo.Prompts) != 1 {
		t.Fatalf("the check must not mutate the repo's prompt set: %d prompts", len(repo.Prompts))
	}

	routed.Routes = map[string]string{"approve": "loop/implement-done"}
	if !insertKeepsRepoValid(repo, routed) {
		t.Fatal("insert must be accepted once the route names a label the repo has")
	}
}
