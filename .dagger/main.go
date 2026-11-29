// Package main is the agentloop CI pipeline expressed as a Dagger module.
//
// Every check that runs in GitHub Actions can also run locally with the same
// container image and the same arguments:
//
//	dagger -m .dagger call check --source=.
//
// The base container is built from .devcontainer/Dockerfile so VS Code Dev
// Containers and CI share one toolchain image; tool versions live in
// .devcontainer/versions.env. See docs/dagger.md for the full picture.
package main

import (
	"context"
	"runtime"
	"strings"

	"main/internal/dagger"

	"golang.org/x/sync/errgroup"
)

// Toolchain versions materialised by the Dagger module. Mirror the
// corresponding pins in .devcontainer/versions.env — see that file for the
// single-source-of-truth policy.
const (
	golangciVersion = "2.12.2"
)

// Agentloop is the module entrypoint. Each exported method becomes a Dagger
// function callable as `dagger call <name>`.
type Agentloop struct{}

// base returns the container shared by every check: the .devcontainer image
// with the repo mounted at /workspace and Go / pnpm / golangci-lint caches
// wired up to Dagger CacheVolumes.
//
// Every check starts from the same Container value so Dagger can dedupe the
// underlying image build across a parallel Check fan-out.
func (m *Agentloop) base(source *dagger.Directory) *dagger.Container {
	devcontainer := source.Directory(".devcontainer")
	img := devcontainer.DockerBuild()
	return img.
		WithFile("/usr/local/bin/golangci-lint", m.golangciLint(),
			dagger.ContainerWithFileOpts{Permissions: 0o755}).
		WithMountedCache("/root/.cache/go-build", dag.CacheVolume("agentloop-go-build")).
		WithMountedCache("/root/go/pkg/mod", dag.CacheVolume("agentloop-go-mod")).
		WithMountedCache("/root/.cache/golangci-lint", dag.CacheVolume("agentloop-golangci")).
		WithMountedCache("/root/.local/share/pnpm/store", dag.CacheVolume("agentloop-pnpm")).
		WithMountedDirectory("/workspace", source).
		WithWorkdir("/workspace").
		WithExec([]string{"sh", "-c", goModDownloadWithRetry})
}

// goModDownloadWithRetry warms the module cache before any check runs, retrying
// a failed download instead of failing the build with it.
//
// proxy.golang.org intermittently drops HTTP/2 streams mid-download:
//
//	github.com/containrrr/shoutrrr@v0.8.0: read "https://proxy.golang.org/.../v0.8.0.zip":
//	stream error: stream ID 67; INTERNAL_ERROR; received from peer
//
// Nothing is wrong with the code or the module — the next attempt succeeds —
// but every check downloads modules implicitly (go vet / build / test / lint
// all do), so a single dropped stream failed the whole pipeline. It has now
// filed four issues on its own (#742, #827, #828 and their predecessors), each
// costing an agent run to triage and close as a flake. A retry is the honest
// response to a flaky peer.
//
// Doing it here rather than in each check means one warmed download serves the
// whole fan-out: the checks share this container, so Dagger runs it once, and
// the go-mod CacheVolume keeps it a no-op on subsequent runs.
//
// Backoff is linear (5s, 10s, 15s, 20s) — this is a transient network fault,
// not a rate limit, so there is nothing to be gentle about; we just need the
// stream not to break twice in a row.
const goModDownloadWithRetry = `
set -eu
for attempt in 1 2 3 4 5; do
  if go mod download; then
    exit 0
  fi
  if [ "$attempt" -eq 5 ]; then
    echo "go mod download failed after 5 attempts" >&2
    exit 1
  fi
  echo "go mod download attempt $attempt failed (module proxy flake?); retrying in $((attempt * 5))s" >&2
  sleep $((attempt * 5))
done
`

// golangciLint returns the pinned golangci-lint binary as a Dagger File.
//
// dag.HTTP is content-addressed by URL: once the tarball has been fetched on
// any run, the Dagger engine reads it from its local BuildKit cache on every
// subsequent build and never contacts github.com again. That turns the
// GitHub-Releases-is-flaky problem (which #569 papered over with a curl
// retry loop inside the Dockerfile) into a "did we cache it once" problem,
// solved by persisting /var/lib/dagger across CI runs.
//
// The sha256 is verified against the official checksums file downloaded
// from the same release so a truncated response or an HTML error page is
// caught rather than silently installed.
func (m *Agentloop) golangciLint() *dagger.File {
	arch := runtime.GOARCH // amd64 / arm64 — matches golangci-lint's release naming.
	name := "golangci-lint-" + golangciVersion + "-linux-" + arch
	base := "https://github.com/golangci/golangci-lint/releases/download/v" + golangciVersion
	tarball := dag.HTTP(base + "/" + name + ".tar.gz")
	checksums := dag.HTTP(base + "/golangci-lint-" + golangciVersion + "-checksums.txt")
	return dag.Container().From("alpine:3.20").
		WithFile("/tmp/"+name+".tar.gz", tarball).
		WithFile("/tmp/checksums.txt", checksums).
		WithWorkdir("/tmp").
		WithExec([]string{"sh", "-eu", "-c",
			"grep '  " + name + ".tar.gz$' checksums.txt | sha256sum -c - && tar -xzf " + name + ".tar.gz"}).
		File("/tmp/" + name + "/golangci-lint")
}

// withSPA returns base with the Web UI bundle built into
// internal/webui/spa/dist. The bundle is a build artifact, not committed (see
// internal/webui/spa/embed.go), so every check that compiles or runs the
// agentloop binary must build it first — otherwise `//go:embed all:dist`
// embeds only the tracked README.md placeholder and the binary ships no UI.
//
// The command is identical across the Build/Test/Doctor call sites, so Dagger's
// content-addressed cache runs it once and reuses the layer for the others.
func (m *Agentloop) withSPA(source *dagger.Directory) *dagger.Container {
	const script = `
set -eu
pnpm install --frozen-lockfile
pnpm run build:spa
`
	return m.base(source).WithExec([]string{"sh", "-c", script})
}

// postgresImage runs the throwaway Postgres server the rundb tests use. Same
// major version as agentloop-pg in production (CloudNativePG, gitops).
const postgresImage = "docker.io/library/postgres:18.7-alpine@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71"

// withPostgres binds a fresh Postgres service as host "postgres" and points
// the rundb tests at it. AGENTLOOP_REQUIRE_PG makes those tests fail instead
// of skipping if the server is missing, so CI cannot pass by skipping them.
func withPostgres(c *dagger.Container) *dagger.Container {
	pg := dag.Container().From(postgresImage).
		// A throwaway server reachable only from this pipeline: trust auth, so
		// no credential appears in the DSN (and none trips the secret scan).
		WithEnvVariable("POSTGRES_HOST_AUTH_METHOD", "trust").
		WithExposedPort(5432).
		AsService()
	return c.
		WithServiceBinding("postgres", pg).
		WithEnvVariable("AGENTLOOP_TEST_PG_DSN", "postgres://postgres@postgres:5432/postgres?sslmode=disable").
		WithEnvVariable("AGENTLOOP_REQUIRE_PG", "1")
}

// Fmt fails if any Go source is not gofmt-clean.
func (m *Agentloop) Fmt(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{"sh", "-eu", "-c",
			`out=$(gofmt -l .); if [ -n "$out" ]; then echo "$out"; exit 1; fi`}).
		Stdout(ctx)
}

// Vet runs `go vet ./...`.
func (m *Agentloop) Vet(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{"go", "vet", "./..."}).
		Stdout(ctx)
}

// Lint runs golangci-lint over the whole module. The .golangci.yaml file in
// the repo root is picked up automatically.
func (m *Agentloop) Lint(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{"golangci-lint", "run", "./..."}).
		Stdout(ctx)
}

// Deadcode fails on whole-program dead code: any function unreachable from the
// agentloop binary's main(). Tests do not count as callers — agentloop is a
// binary, so a function only a test reaches ships in nothing and is dead.
// golangci-lint's `unused` linter cannot see this class (it only flags
// unexported symbols unused within their own package). See scripts/deadcode.sh.
func (m *Agentloop) Deadcode(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{"bash", "scripts/deadcode.sh"}).
		Stdout(ctx)
}

// OpenAPILint runs the redocly linter against api/openapi.yaml using the
// project's redocly config.
func (m *Agentloop) OpenAPILint(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{"redocly", "lint", "--config", "api/redocly.yaml", "api/openapi.yaml"}).
		Stdout(ctx)
}

// Shellcheck lints every shell script tracked in the repo. The file list is
// enumerated explicitly (rather than via a `find` glob) so a script added in
// the future without also being registered here fails review, matching how
// each check in this file names its inputs directly.
func (m *Agentloop) Shellcheck(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{
			"shellcheck",
			"./run",
			"scripts/deadcode.sh",
			"scripts/ensure-env.sh",
			"scripts/dump-changelog.sh",
			"contrib/devcontainer-feature/src/agentloop/install.sh",
		}).
		Stdout(ctx)
}

// SvelteCheck runs svelte-check (a TypeScript + Svelte type checker / linter)
// over the frontend. The check:spa script is defined in package.json; running
// it through pnpm reuses the frontend's own toolchain pinning rather than
// installing svelte-check separately here.
func (m *Agentloop) SvelteCheck(ctx context.Context, source *dagger.Directory) (string, error) {
	const script = `
set -eu
pnpm install --frozen-lockfile
pnpm run check:spa
`
	return m.base(source).
		WithExec([]string{"sh", "-c", script}).
		Stdout(ctx)
}

// CodegenDrift regenerates the API clients (Go + TS) and the config JSON
// schema, then fails if any of the committed sources differ. This is the
// contract that keeps api/openapi.yaml the single source of truth.
//
// The check snapshots the generated files first instead of using `git diff`
// so it does not depend on .git being mounted into the container.
func (m *Agentloop) CodegenDrift(ctx context.Context, source *dagger.Directory) (string, error) {
	const script = `
set -eu
mkdir -p /tmp/before
cp internal/webui/apiv1/zz_generated.go /tmp/before/zz_generated.go
cp frontend/src/lib/api/openapi.d.ts /tmp/before/openapi.d.ts

go generate ./...
pnpm install --frozen-lockfile
pnpm run generate:api-ts

fail=0
for pair in \
  internal/webui/apiv1/zz_generated.go:/tmp/before/zz_generated.go \
  frontend/src/lib/api/openapi.d.ts:/tmp/before/openapi.d.ts; do
  now="${pair%%:*}"
  before="${pair##*:}"
  if ! diff -u "$before" "$now"; then
    echo "::error::$now is out of date; run 'task generate' and commit the result" >&2
    fail=1
  fi
done
exit $fail
`
	return m.base(source).
		WithExec([]string{"sh", "-c", script}).
		Stdout(ctx)
}

// Build runs `go build ./...`. The SPA is built first so the embedded Web UI
// bundle is real — a build proves the whole binary, UI included, compiles.
func (m *Agentloop) Build(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.withSPA(source).
		WithExec([]string{"go", "build", "./..."}).
		Stdout(ctx)
}

// Test runs `go test ./...`. Build and module caches are shared with the
// other checks via the base container's CacheVolumes. The SPA is built first so
// internal/webui/spa's embed test sees a real bundle rather than skipping.
func (m *Agentloop) Test(ctx context.Context, source *dagger.Directory) (string, error) {
	return withPostgres(m.withSPA(source)).
		WithExec([]string{"go", "test", "./..."}).
		Stdout(ctx)
}

// TestRace runs `go test -race ./...`. Nothing else in the pipeline exercises
// the race detector, yet the codebase leans heavily on goroutines / errgroup /
// mutexes / channels (runstore, workers, ci-gate), which is exactly the class
// of concurrency bug -race catches. It is Check's only test step (it runs every
// test the plain Test runs), and reuses withSPA for the same reason Test does
// (the embed test needs a real bundle).
//
// The golang:*-bookworm base ships gcc with CGO on by default, so -race links
// cleanly without a Dockerfile change.
func (m *Agentloop) TestRace(ctx context.Context, source *dagger.Directory) (string, error) {
	return withPostgres(m.withSPA(source)).
		WithExec([]string{"go", "test", "-race", "./..."}).
		Stdout(ctx)
}

// EchoDummySecret runs a noisy `bash -x` block that prints the hardcoded
// integration-test dummy secret. The daemon's OTLP receiver always rewrites
// "super-secret-dummy-value-12345" to [REDACTED] before persisting spans /
// logs, so once this step has run the trace produced by `dagger check` must
// not contain the raw value anywhere. GitHub CI exports no spans (hosted
// runners can't reach the collector), so the contract is exercised end to end
// only when `task ci` runs with an OTLP endpoint pointing at a daemon.
func (m *Agentloop) EchoDummySecret(ctx context.Context, source *dagger.Directory) (string, error) {
	return m.base(source).
		WithExec([]string{"bash", "-c", "set -x; echo 'super-secret-dummy-value-12345'"}).
		Stdout(ctx)
}

// Doctor exercises the worker environment contract defined in
// internal/doctor by running `agentloop doctor --profile ci` inside the CI
// image with the same binaries the worker Pod expects: the built agentloop
// itself, acpx from pnpm-lock.yaml, and git from the base container.
//
// This is the guard that catches Dockerfile / PATH regressions inside
// agentloop's own repo: a change that breaks binary availability or the git
// credential helper fails this step instead of failing production runs — the
// class of incident described in #604.
func (m *Agentloop) Doctor(ctx context.Context, source *dagger.Directory) (string, error) {
	const script = `
set -eu
# Build the agentloop binary the doctor will probe. Match the runtime image's
# install path so /agentloop-bin overrides do not confuse a reader. Building
# ./... first (same flags, so it shares the build cache) also covers the other
# main packages, e.g. cmd/agentloop-client; Check has no separate build step.
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go build -o /usr/local/bin/agentloop ./

# Install acpx from pnpm-lock.yaml so bin.acpx resolves, mirroring the worker
# image's install step.
pnpm install --frozen-lockfile
export PATH="/workspace/node_modules/.bin:$PATH"

# The env.required check asserts XDG_CACHE_HOME is set the way the shipped
# worker manifest sets it. The devcontainer image does not set it — the
# runtime one does — so mirror that here.
export XDG_CACHE_HOME=/root/.cache

# Doctor gets the profile=ci contract: everything worker asserts, but the
# credential helper accepts an injected marker token so this runs without a
# real forge secret. Agent CLIs and the basic tools contract (rg/fd/gh/…)
# live in the worker image, not this CI image; doctor's job here is to guard
# the agentloop-owned pieces (agentloop, acpx, git, credential helper), so
# --agent "" and --tool "" disable both bin.agent and bin.tools while every
# other check still runs. --shadow-root points at an empty dir so the
# no-shadow check reports pass while still exercising the code path.
mkdir -p /workspace/ci-shadow-probe
agentloop doctor \
  --profile ci \
  --host github.com \
  --agent "" \
  --tool "" \
  --shadow-root /workspace/ci-shadow-probe \
  --home /root \
  --format text
`
	// withSPA so the doctor probes the same binary CI ships — one with the Web
	// UI embedded. Its own pnpm install below is then a cache no-op.
	return m.withSPA(source).
		WithExec([]string{"bash", "-c", script}).
		Stdout(ctx)
}

// Check runs every CI step in parallel and aggregates failures. The output
// is the concatenated stdout of each step, ordered by completion.
//
// This is what `task ci` and the GitHub Actions workflow both call so a green
// `dagger call check` locally implies a green CI run.
func (m *Agentloop) Check(ctx context.Context, source *dagger.Directory) (string, error) {
	steps := []struct {
		name string
		run  func(context.Context, *dagger.Directory) (string, error)
	}{
		// vet, build and the plain test run are callable on their own but not
		// part of Check: golangci-lint runs govet, test-race runs every test
		// plain test runs, and doctor builds every package. Each of them was a
		// full extra compile of the tree on a cold-cache hosted runner.
		{"fmt", m.Fmt},
		{"lint", m.Lint},
		{"deadcode", m.Deadcode},
		{"openapi-lint", m.OpenAPILint},
		{"shellcheck", m.Shellcheck},
		{"svelte-check", m.SvelteCheck},
		{"codegen-drift", m.CodegenDrift},
		{"test-race", m.TestRace},
		{"echo-dummy-secret", m.EchoDummySecret},
		{"doctor", m.Doctor},
	}

	// A plain errgroup (not errgroup.WithContext) on purpose: WithContext
	// cancels the shared context the instant the first step fails, which aborts
	// every sibling still running and leaves them with empty output. A run that
	// had both a fmt error and a test failure would then report only one, and a
	// re-run costs another CI run to surface the second. Here
	// each step gets the original ctx and runs to completion, so joinResults
	// reports every failure in one pass; g.Wait() still returns non-nil so the
	// overall check stays red.
	var g errgroup.Group
	results := make([]checkResult, len(steps))
	for i, step := range steps {
		i, step := i, step
		g.Go(func() error {
			out, err := step.run(ctx, source)
			results[i] = checkResult{name: step.name, out: out, err: err}
			return err
		})
	}
	err := g.Wait()
	return joinResults(results), err
}

type checkResult struct {
	name string
	out  string
	err  error
}

func joinResults(rs []checkResult) string {
	var b strings.Builder
	for _, r := range rs {
		if r.name == "" {
			continue
		}
		b.WriteString("=== ")
		b.WriteString(r.name)
		b.WriteString(" ===\n")
		b.WriteString(r.out)
		if !strings.HasSuffix(r.out, "\n") {
			b.WriteString("\n")
		}
		// On failure the step's stdout is usually empty (the exec never
		// produced any) and the detail lives in the error, so surface it under
		// the same header rather than dropping it.
		if r.err != nil {
			b.WriteString(r.err.Error())
			b.WriteString("\n")
		}
	}
	return b.String()
}
