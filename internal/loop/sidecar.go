package loop

import "github.com/guettli/agentloop/internal/agent"

// StartFailureFile is the per-run sidecar written by writeStartFailure when
// the worker never produced a usable result — the classifier's diagnosis
// persisted alongside the run directory so the Web UI can render a "Failure
// reason" card without a Kubernetes round-trip (issue #602).
const StartFailureFile = "start-failure.json"

// SidecarKind classifies a per-run sidecar file for the Web UI.
//
//   - "log" means the file is a log-shaped stream the UI should render on the
//     dedicated logs view (stderr, worker pod log, worker pod events).
//   - "artifact" means the file is a download-only artifact (output.json,
//     prompt.md, start-failure.json).
type SidecarKind string

const (
	SidecarKindLog      SidecarKind = "log"
	SidecarKindArtifact SidecarKind = "artifact"
)

// Sidecar names one file that may land in a per-run directory alongside the
// core output.json. The registry keeps this list in one place so raw-file
// serving, download links, and the logs view all agree on what exists.
type Sidecar struct {
	Name  string
	Kind  SidecarKind
	Label string
}

// Sidecars enumerates every per-run sidecar the Web UI knows about. Adding a
// new file goes here — the raw-file allow-list in internal/webui/data.go and
// the SPA logs view both iterate this list.
var Sidecars = []Sidecar{
	{Name: agent.OutputFile, Kind: SidecarKindArtifact, Label: "output.json"},
	{Name: agent.PromptFile, Kind: SidecarKindArtifact, Label: "prompt.md"},
	{Name: agent.StderrFile, Kind: SidecarKindLog, Label: "Stderr"},
	{Name: WorkerPodLogFile, Kind: SidecarKindLog, Label: "Worker log"},
	{Name: WorkerPodEventsFile, Kind: SidecarKindLog, Label: "Worker events"},
	{Name: StartFailureFile, Kind: SidecarKindArtifact, Label: "start-failure.json"},
}
