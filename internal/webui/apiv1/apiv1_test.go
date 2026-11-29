package apiv1_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestGeneratedBoundaryCompiles asserts that the generated `zz_generated.go`
// surface still compiles AND still presents the entry points everything else
// in the SPA rewrite will lean on:
//
//   - `ServerInterface` (the handler contract the future server implements)
//   - `HandlerFromMux` (wires that contract into a `*http.ServeMux`)
//   - `GetSwagger` (the embedded spec, used in future runtime validation)
//
// Failing the test means the spec changed in a way that dropped these
// guarantees — which would be a breaking change to the v1 contract.
func TestGeneratedBoundaryCompiles(t *testing.T) {
	var _ apiv1.ServerInterface = (*stubServer)(nil)
	if reflect.TypeOf(apiv1.HandlerFromMux).Kind() != reflect.Func {
		t.Fatalf("HandlerFromMux is not a func")
	}
	if _, err := apiv1.GetSwagger(); err != nil {
		t.Fatalf("GetSwagger: %v", err)
	}
}

// stubServer is a do-nothing implementation kept locally — it exists only to
// prove that `ServerInterface` is implementable in its current shape. When
// the real server lands in a follow-up issue, the assertion above migrates
// onto it and this stub goes away.
type stubServer struct{}

func (stubServer) GetDashboard(http.ResponseWriter, *http.Request) {}
func (stubServer) ListLoops(http.ResponseWriter, *http.Request)    {}
func (stubServer) ListLoopIssues(http.ResponseWriter, *http.Request, string, apiv1.ListLoopIssuesParams) {
}
func (stubServer) CreateLoopIssue(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) GetLoopTokenStats(http.ResponseWriter, *http.Request, string, apiv1.GetLoopTokenStatsParams) {
}
func (stubServer) GetRunCostStats(http.ResponseWriter, *http.Request, apiv1.GetRunCostStatsParams) {
}
func (stubServer) GetChangelog(http.ResponseWriter, *http.Request) {}
func (stubServer) GetIssue(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) GetPRDiff(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) GetPlanDiff(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) ListIssueRuns(http.ResponseWriter, *http.Request, string, int32, apiv1.ListIssueRunsParams) {
}
func (stubServer) GetRun(http.ResponseWriter, *http.Request, string, int32, string) {
}
func (stubServer) GetRunFile(http.ResponseWriter, *http.Request, string, int32, string, apiv1.GetRunFileParamsFile) {
}
func (stubServer) GetGlobalLock(http.ResponseWriter, *http.Request)     {}
func (stubServer) ListRateLimits(http.ResponseWriter, *http.Request)    {}
func (stubServer) GetForgeAPIBudget(http.ResponseWriter, *http.Request) {}
func (stubServer) GetForgeAPIUsage(http.ResponseWriter, *http.Request, apiv1.GetForgeAPIUsageParams) {
}
func (stubServer) GetEvents(http.ResponseWriter, *http.Request)            {}
func (stubServer) ListPendingPasskeys(http.ResponseWriter, *http.Request)  {}
func (stubServer) ListApprovedPasskeys(http.ResponseWriter, *http.Request) {}
func (stubServer) ApprovePendingPasskey(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) RejectPendingPasskey(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) ListTokens(http.ResponseWriter, *http.Request)  {}
func (stubServer) CreateToken(http.ResponseWriter, *http.Request) {}
func (stubServer) RevokeToken(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) GetMe(http.ResponseWriter, *http.Request)            {}
func (stubServer) ConnectForge(http.ResponseWriter, *http.Request)     {}
func (stubServer) ListMyForgeRepos(http.ResponseWriter, *http.Request) {}
func (stubServer) DisconnectForge(http.ResponseWriter, *http.Request) {
}
func (stubServer) TransitionIssue(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) MarkIssueUrgent(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) ClearIssueUrgent(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) ClearIssueSupervisor(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) MarkIssueAutomerge(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) ClearIssueAutomerge(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) CommentOnIssue(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) AbandonIssue(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) ReopenIssue(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) CloseIssue(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) MergeIssuePR(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) GetIssueChat(http.ResponseWriter, *http.Request, string, int32, apiv1.GetIssueChatParams) {
}
func (stubServer) PostIssueChatMessage(http.ResponseWriter, *http.Request, string, int32) {
}
func (stubServer) ListRepoChats(http.ResponseWriter, *http.Request, string)  {}
func (stubServer) CreateRepoChat(http.ResponseWriter, *http.Request, string) {}
func (stubServer) GetRepoChat(http.ResponseWriter, *http.Request, string, string, apiv1.GetRepoChatParams) {
}
func (stubServer) PostRepoChatMessage(http.ResponseWriter, *http.Request, string, string) {
}
func (stubServer) ListKnownUsernames(http.ResponseWriter, *http.Request, apiv1.ListKnownUsernamesParams) {
}
func (stubServer) ListRepos(http.ResponseWriter, *http.Request)       {}
func (stubServer) CreateRepo(http.ResponseWriter, *http.Request)      {}
func (stubServer) GetRepo(http.ResponseWriter, *http.Request, string) {}
func (stubServer) DeleteRepo(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) UpdateRepoIdentity(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) UpdateRepoAlerts(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) GetRepoAcpxConfig(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) UpdateRepoAcpxConfig(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) UpdateRepoInfra(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) UpdateRepoWebhook(http.ResponseWriter, *http.Request, string) {
}
func (stubServer) ListRepoPrompts(http.ResponseWriter, *http.Request, string) {}
func (stubServer) GetRepoPrompt(http.ResponseWriter, *http.Request, string, string) {
}
func (stubServer) UpdateRepoPrompt(http.ResponseWriter, *http.Request, string, string) {
}
func (stubServer) ListRepoWorkspaces(http.ResponseWriter, *http.Request, string)           {}
func (stubServer) CreateRepoWorkspace(http.ResponseWriter, *http.Request, string)          {}
func (stubServer) DeleteRepoWorkspace(http.ResponseWriter, *http.Request, string, string)  {}
func (stubServer) SuspendRepoWorkspace(http.ResponseWriter, *http.Request, string, string) {}
func (stubServer) ResumeRepoWorkspace(http.ResponseWriter, *http.Request, string, string)  {}
func (stubServer) ConnectRepoWorkspaceSSH(http.ResponseWriter, *http.Request, string, string) {
}
func (stubServer) ListSSHKeys(http.ResponseWriter, *http.Request)          {}
func (stubServer) AddSSHKey(http.ResponseWriter, *http.Request)            {}
func (stubServer) DeleteSSHKey(http.ResponseWriter, *http.Request, string) {}
func (stubServer) DeleteRepoPrompt(http.ResponseWriter, *http.Request, string, string) {
}
func (stubServer) GetIssueTakeover(http.ResponseWriter, *http.Request, apiv1.LoopName, apiv1.IssueNumber) {
}
func (stubServer) TakeOverIssue(http.ResponseWriter, *http.Request, apiv1.LoopName, apiv1.IssueNumber) {
}
func (stubServer) HandBackIssue(http.ResponseWriter, *http.Request, apiv1.LoopName, apiv1.IssueNumber) {
}
