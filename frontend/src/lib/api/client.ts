// Typed fetch wrapper over the v1 API. Every call carries the session cookie
// (credentials: "include") so the passkey session authenticates the request;
// action endpoints additionally resolve the caller's connected forge identity
// server-side (see the "Web UI" note in README.md).

import type { components } from "./index";

type Schemas = components["schemas"];
export type MeView = Schemas["MeView"];
export type ForgeIdentityView = Schemas["ForgeIdentityView"];
export type ForgeConnectRequest = Schemas["ForgeConnectRequest"];
export type ForgeReposView = Schemas["ForgeReposView"];
export type ForgeRepoSummary = Schemas["ForgeRepoSummary"];
export type DashboardView = Schemas["DashboardView"];
export type RecentIssueRow = Schemas["RecentIssueRow"];
export type WaitingForYouView = Schemas["WaitingForYouView"];
export type WaitingRow = Schemas["WaitingRow"];
export type LoopView = Schemas["LoopView"];
export type IssueView = Schemas["IssueView"];
export type IssuesPage = Schemas["IssuesPage"];
export type IssueDetail = Schemas["IssueDetail"];
export type CreateIssueRequest = Schemas["CreateIssueRequest"];
export type CreatedIssueView = Schemas["CreatedIssueView"];
export type RunView = Schemas["RunView"];
export type RunDetail = Schemas["RunDetail"];
export type RunResult = Schemas["RunResult"];
export type StartFailureView = Schemas["StartFailureView"];
export type Transcript = Schemas["Transcript"];
export type TranscriptEntry = Schemas["TranscriptEntry"];
export type TimelineSegment = Schemas["TimelineSegment"];
export type TimelineEvent = Schemas["TimelineEvent"];
export type SummaryView = Schemas["SummaryView"];
export type FeedbackReceived = Schemas["FeedbackReceived"];
export type TokenStatsView = Schemas["TokenStatsView"];
export type TokenIssueRow = Schemas["TokenIssueRow"];
export type TokenDayBucket = Schemas["TokenDayBucket"];
export type RunCostStatsView = Schemas["RunCostStatsView"];
export type RunCostRow = Schemas["RunCostRow"];
export type RunCostGroup = Schemas["RunCostGroup"];
export type RunCostIssueGroup = Schemas["RunCostIssueGroup"];
export type RunCostDayBucket = Schemas["RunCostDayBucket"];
export type RateLimitsView = Schemas["RateLimitsView"];
export type RateLimitEntry = Schemas["RateLimitEntry"];
export type ForgeAPIBudgetView = Schemas["ForgeAPIBudgetView"];
export type ForgeAPICallBucket = Schemas["ForgeAPICallBucket"];
export type ForgeAPIResourceBudget = Schemas["ForgeAPIResourceBudget"];
export type ForgeAPIUsageView = Schemas["ForgeAPIUsageView"];
export type ForgeAPIUsageWindow = "1h" | "24h" | "7d" | "30d";
export type ForgeAPIUsageGroupBy = "op" | "route" | "repo" | "loop";
export type PlanDiff = Schemas["PlanDiff"];
export type PRDiff = Schemas["PRDiff"];
export type PRDiffFile = Schemas["PRDiffFile"];
export type ChatView = Schemas["ChatView"];
export type ChatThreadView = Schemas["ChatThreadView"];
export type ChatMessageView = Schemas["ChatMessageView"];
export type ChatMessageRequest = Schemas["ChatMessageRequest"];
export type ChatChanged = Schemas["ChatChanged"];
export type RepoChatView = Schemas["RepoChatView"];
export type RepoChatSummary = Schemas["RepoChatSummary"];
export type RepoChatList = Schemas["RepoChatList"];
export type RepoChatRunView = Schemas["RepoChatRunView"];
export type RepoChatActivityStep = Schemas["RepoChatActivityStep"];
export type RepoConfigView = Schemas["RepoConfigView"];
export type RepoIdentity = Schemas["RepoIdentity"];
export type RepoAlerts = Schemas["RepoAlerts"];
export type RepoInfra = Schemas["RepoInfra"];
export type RepoWebhookView = Schemas["RepoWebhookView"];
export type RepoIdentityUpdate = Schemas["RepoIdentityUpdate"];
export type RepoAlertsUpdate = Schemas["RepoAlertsUpdate"];
export type RepoInfraUpdate = Schemas["RepoInfraUpdate"];
export type RepoAcpxConfigView = Schemas["RepoAcpxConfigView"];
export type RepoAcpxConfigUpdate = Schemas["RepoAcpxConfigUpdate"];
export type RepoWebhookUpdate = Schemas["RepoWebhookUpdate"];
export type RepoCreate = Schemas["RepoCreate"];
export type KnownUsernamesView = Schemas["KnownUsernamesView"];
export type PromptView = Schemas["PromptView"];
export type Workspace = Schemas["Workspace"];
export type WorkspaceCreate = Schemas["WorkspaceCreate"];
export type IssueTakeover = Schemas["IssueTakeover"];
export type IssueTakeoverState = Schemas["IssueTakeoverState"];
export type IssueHandbackRequest = Schemas["IssueHandbackRequest"];
export type DevHandback = Schemas["DevHandback"];
export type SSHKey = Schemas["SSHKey"];
export type CLILoginDetails = {
  userCode: string;
  client: string;
  keyFingerprint?: string;
  keyComment?: string;
  from: string;
  expiresAt: string;
};
export type CLILoginDecision = { status: string; keyAdded?: boolean; keyProblem?: string };
export type TokenCreated = Schemas["TokenCreated"];
export type PromptUpdate = Schemas["PromptUpdate"];
export type ChangelogView = Schemas["ChangelogView"];
export type ChangelogCommit = Schemas["ChangelogCommit"];
export type InstallEntry = Schemas["InstallEntry"];
export type BuildInfoView = Schemas["BuildInfoView"];

// ClaudeAuthStatus mirrors the hand-written /api/v1/claude-auth response (not
// part of the codegen surface — see internal/webui/claudeauth.go).
export type ClaudeAuthStatus = {
  connected: boolean;
  expired: boolean;
  inProgress: boolean;
  account?: string;
  subscriptionType?: string;
  expiresAt?: string;
  // authHold is true when loops are parked because real runs are failing to
  // authenticate. Unlike `expired`, which only reflects the token's stored
  // expiry, this reports what the agent actually observed — a revoked token
  // looks unexpired on disk (issue #794).
  authHold: boolean;
  authHoldLoops?: string[];
  // authHoldError is the sanitized failure a parked run actually reported, so
  // the banner can quote what happened instead of asserting an unverified
  // "expired / revoked / 401" the classifier never established (issue #1163).
  authHoldError?: string;
  // expiringSoon is true when the token is still valid but within a few days
  // of its stored expiry. It drives a low-severity heads-up banner so the
  // operator can reconnect at a convenient time (issue #966). In setup-token
  // mode the window is 30 days, not 7: rotating a year-long credential is a
  // scheduled chore, not a reaction.
  expiringSoon: boolean;
  daysUntilExpiry?: number;
  // mode names the credential the fleet authenticates with (issue #1352):
  //
  //   "oauth"        the subscription session this page's reconnect flow
  //                  manages — the default, documented path.
  //   "setup-token"  an agentloop-managed long-lived (~1 year) token.
  //   "operator-env" a credential supplied through the worker environment,
  //                  whose expiry the daemon does not know. Every expiry
  //                  field above is silent in this mode, which is why the
  //                  mode has to be rendered rather than inferred.
  mode: "oauth" | "setup-token" | "operator-env";
  // mintedAt is when a setup-token was stored, in setup-token mode.
  mintedAt?: string;
  // expiresAtSource says where `expiresAt` came from in setup-token mode:
  // "cli" (printed by the CLI), "operator" (typed in by a human who read it
  // from Anthropic) or "estimated" (a guess from the one-year lifetime). The
  // UI must mark "estimated" as such — a token that in fact lapses earlier
  // gives no advance warning at all, so presenting a guess as a confirmed
  // date is the one way this mode can silently stop a fleet.
  expiresAtSource?: "cli" | "operator" | "estimated";
  // setupTokenEnabled reports whether the experimental setup-token entry
  // points are open on this daemon. The card that manages the token renders
  // only when they are; the endpoints 404 otherwise.
  setupTokenEnabled: boolean;
};

// GeminiAuthStatus mirrors the hand-written /api/v1/gemini-auth response (not
// part of the codegen surface — see internal/webui/geminiauth.go). Gemini has
// no scriptable OAuth, so the Web UI manages the API key the CLI reads from
// ~/.gemini/.env rather than driving a login flow.
export type GeminiAuthStatus = {
  // connected is true when a GEMINI_API_KEY is stored on the daemon.
  connected: boolean;
  // keyHint is a masked form of the stored key (first4…last4).
  keyHint?: string;
  // validated is true when the most recent save confirmed the key live
  // against the API (set only by the save response, never a plain status read).
  validated: boolean;
  // detail carries a short note, e.g. "saved but could not be verified".
  detail?: string;
};

// AgentQuotaStatus mirrors the hand-written /api/v1/agent-quota response
// (see internal/webui/agentquota.go). It reports the loops currently parked
// in an Anthropic-quota rate-limit cooldown so the SPA can render a global
// banner similar to the reconnect one (issue #909).
export type AgentQuotaStatus = {
  active: boolean;
  soonestLimitedUntil?: string;
  // scope classifies the soonest-resuming loop's quota — "weekly" for the
  // multi-day cap, empty/undefined for the hourly limit — so the banner can
  // pick a distinct heading (issue #1145).
  scope?: string;
  // message is the original Anthropic quota error text (account suffix
  // stripped), shown verbatim in the banner (issue #1145).
  message?: string;
  loops?: {
    name: string;
    limitedUntil: string;
    scope?: string;
    message?: string;
  }[];
};

// ReviewHoldStatus mirrors the hand-written /api/v1/review-holds response
// (see internal/webui/reviewhold.go). It reports the loops whose review lane is
// parked because the reviewing agent cannot start, so the SPA can render a
// global banner — a parked lane escalates nothing, so this is the UI's only
// window onto it.
export type ReviewHoldStatus = {
  active: boolean;
  loops?: {
    name: string;
    agent?: string;
    prompt?: string;
    detail?: string;
    since?: string;
  }[];
};

// ForgeAuthStatus mirrors the hand-written /api/v1/forge-auth response (see
// internal/webui/forgetoken.go). It reports the shared forge token's health so
// the SPA can render a global banner (issue #973): action-required once loops
// come back 401, low-severity while the token is still valid but within a week
// of expiry.
export type ForgeAuthStatus = {
  // unauthorized is true when at least one loop's forge calls are currently
  // 401ing — the token is invalid, revoked or expired.
  unauthorized: boolean;
  unauthorizedLoops?: string[];
  // expiresAt is the soonest token expiry across loops, when the forge
  // reported one.
  expiresAt?: string;
  // expiringSoon is true when the token is still valid but within a week of
  // expiry; it drives the low-severity heads-up banner.
  expiringSoon: boolean;
  daysUntilExpiry?: number;
  // tokenSources names where the daemon reads the shared token, e.g.
  // ["GITHUB_TOKEN"], so the banner says which credential to rotate.
  tokenSources?: string[];
  // personal is the caller's own connected forge PAT, which Web UI actions
  // (comments, labels, new issues) run as. Absent when none is connected.
  personal?: PersonalForgeAuthStatus;
};

export type PersonalForgeAuthStatus = {
  login: string;
  domain: string;
  // rejected is true when the forge answered 401 for the PAT on the last
  // verification or action.
  rejected: boolean;
  rejectedAt?: string;
  expiresAt?: string;
  expired: boolean;
  expiringSoon: boolean;
  daysUntilExpiry?: number;
};

// ApiError carries the HTTP status and the optional machine-readable `code`
// (e.g. "forge-not-connected") so callers branch without parsing prose.
export class ApiError extends Error {
  status: number;
  code?: string;
  constructor(status: number, message: string, code?: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const init: RequestInit = { method, credentials: "include" };
  if (body !== undefined) {
    init.headers = { "content-type": "application/json" };
    init.body = JSON.stringify(body);
  }
  const resp = await fetch(path, init);
  if (resp.status === 204 || resp.status === 202) {
    return undefined as T;
  }
  const text = await resp.text();
  let data: unknown = undefined;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = text;
    }
  }
  if (!resp.ok) {
    const err = (data ?? {}) as { error?: string; code?: string };
    throw new ApiError(resp.status, err.error || resp.statusText, err.code);
  }
  return data as T;
}

// AttachmentUpload mirrors the hand-written attachment upload response (not
// part of the codegen surface — see internal/webui/attachments.go). url is
// absolute so it renders in the forge and can be fetched by the worker pod.
export type AttachmentUpload = {
  url: string;
  filename: string;
  contentType: string;
  size: number;
};

// maxAttachmentBytes mirrors the server-side 5 MB cap so the picker can reject
// an oversized file before uploading it (internal/webui/attachments.go).
export const maxAttachmentBytes = 5 * 1024 * 1024;

// uploadAttachment posts a single file as multipart/form-data to the loop's
// attachment endpoint and returns its public URL. Deliberately a sibling of
// request() rather than a caller: it must NOT set a JSON content-type so the
// browser can attach the multipart boundary itself.
export async function uploadAttachment(
  loop: string,
  file: File,
): Promise<AttachmentUpload> {
  const form = new FormData();
  form.append("file", file);
  const resp = await fetch(
    `/api/v1/loops/${encodeURIComponent(loop)}/attachments`,
    { method: "POST", credentials: "include", body: form },
  );
  const text = await resp.text();
  let data: unknown = undefined;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = text;
    }
  }
  if (!resp.ok) {
    const err = (data ?? {}) as { error?: string; code?: string };
    throw new ApiError(resp.status, err.error || resp.statusText, err.code);
  }
  return data as AttachmentUpload;
}

export const api = {
  uploadAttachment,
  getMe: () => request<MeView>("GET", "/api/v1/me"),
  connectForge: (req: ForgeConnectRequest) =>
    request<ForgeIdentityView>("PUT", "/api/v1/me/forge", req),
  disconnectForge: () => request<void>("DELETE", "/api/v1/me/forge"),
  // listMyForgeRepos returns the repositories owned by the connected forge
  // login, for the Add-repo "Browse my repos" picker (issue #1095). Returns
  // 409 (code forge-not-connected) when no token is connected.
  listMyForgeRepos: () =>
    request<ForgeReposView>("GET", "/api/v1/me/forge-repos"),

  getDashboard: () => request<DashboardView>("GET", "/api/v1/dashboard"),
  listLoops: () => request<LoopView[]>("GET", "/api/v1/loops"),
  listIssues: (
    loop: string,
    opts?: {
      offset?: number;
      limit?: number;
      q?: string;
      wait?: string[];
      label?: string[];
      hasPR?: boolean;
      ageMinSeconds?: number;
      ageMaxSeconds?: number;
    },
  ) => {
    const params = new URLSearchParams();
    if (opts?.offset != null) params.set("offset", String(opts.offset));
    if (opts?.limit != null) params.set("limit", String(opts.limit));
    if (opts?.q) params.set("q", opts.q);
    for (const w of opts?.wait ?? []) params.append("wait", w);
    for (const l of opts?.label ?? []) params.append("label", l);
    if (opts?.hasPR !== undefined) params.set("hasPR", String(opts.hasPR));
    if (opts?.ageMinSeconds != null)
      params.set("ageMinSeconds", String(opts.ageMinSeconds));
    if (opts?.ageMaxSeconds != null)
      params.set("ageMaxSeconds", String(opts.ageMaxSeconds));
    const qs = params.toString();
    return request<IssuesPage>(
      "GET",
      `/api/v1/loops/${encodeURIComponent(loop)}/issues${qs ? `?${qs}` : ""}`,
    );
  },
  getIssue: (loop: string, n: number) =>
    request<IssueDetail>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}`),
  getPlanDiff: (loop: string, n: number) =>
    request<PlanDiff>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/plan-diff`),
  getPRDiff: (loop: string, n: number) =>
    request<PRDiff>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/pr-diff`),
  getRun: (loop: string, n: number, run: string) =>
    request<RunDetail>(
      "GET",
      `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/runs/${encodeURIComponent(run)}`,
    ),
  // runFileURL builds the raw-file view URL. The endpoint serves the file
  // inline with its real Content-Type, so callers open it in a new tab
  // (`target="_blank"`) rather than triggering a download.
  runFileURL: (
    loop: string,
    n: number,
    run: string,
    file:
      | "output.json"
      | "prompt.md"
      | "stderr"
      | "start-failure.json"
      | "worker-pod.log"
      | "worker-pod-events.txt",
  ) =>
    `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/runs/${encodeURIComponent(run)}/files/${file}`,
  getLoopTokens: (loop: string, opts?: { days?: number }) => {
    const params = new URLSearchParams();
    if (opts?.days != null) params.set("days", String(opts.days));
    const qs = params.toString();
    return request<TokenStatsView>(
      "GET",
      `/api/v1/loops/${encodeURIComponent(loop)}/stats/tokens${qs ? `?${qs}` : ""}`,
    );
  },
  getChangelog: () => request<ChangelogView>("GET", "/api/v1/changelog"),
  getRunCostStats: (opts?: { days?: number }) => {
    const params = new URLSearchParams();
    if (opts?.days != null) params.set("days", String(opts.days));
    const qs = params.toString();
    return request<RunCostStatsView>("GET", `/api/v1/stats/runs${qs ? `?${qs}` : ""}`);
  },

  listRateLimits: () => request<RateLimitsView>("GET", "/api/v1/rate-limits"),

  getForgeAPIBudget: () =>
    request<ForgeAPIBudgetView>("GET", "/api/v1/forge-api/budget"),

  getForgeAPIUsage: (opts?: {
    window?: ForgeAPIUsageWindow;
    groupBy?: ForgeAPIUsageGroupBy;
    limit?: number;
  }) => {
    const params = new URLSearchParams();
    if (opts?.window) params.set("window", opts.window);
    if (opts?.groupBy) params.set("groupBy", opts.groupBy);
    if (opts?.limit != null) params.set("limit", String(opts.limit));
    const qs = params.toString();
    return request<ForgeAPIUsageView>(
      "GET",
      `/api/v1/forge-api/usage${qs ? `?${qs}` : ""}`,
    );
  },

  transition: (loop: string, n: number, to: string) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/transition`, { to }),
  // Developer takeover of an issue (#1516 B3).
  getIssueTakeover: (loop: string, n: number) =>
    request<IssueTakeoverState>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/takeover`),
  takeOverIssue: (loop: string, n: number) =>
    request<IssueTakeover>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/takeover`),
  handBackIssue: (loop: string, n: number, body: IssueHandbackRequest) =>
    request<DevHandback>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/handback`, body),
  markUrgent: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/urgent`),
  clearUrgent: (loop: string, n: number) =>
    request<void>("DELETE", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/urgent`),
  clearSupervisor: (loop: string, n: number) =>
    request<void>("DELETE", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/supervisor`),
  markAutomerge: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/automerge`),
  clearAutomerge: (loop: string, n: number) =>
    request<void>("DELETE", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/automerge`),
  comment: (loop: string, n: number, text: string) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/comments`, { body: text }),
  // Open a fresh issue on the loop's forge repo. The server labels it loop/plan
  // so the loop picks it up — this never routes through the repo chat (#1061).
  createIssue: (loop: string, req: CreateIssueRequest) =>
    request<CreatedIssueView>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues`, req),
  abandon: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/abandon`),
  reopen: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/reopen`),
  close: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/close`),
  mergePR: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/merge-pr`),

  getChat: (loop: string, n: number, opts?: { since?: number }) => {
    const params = new URLSearchParams();
    if (opts?.since != null) params.set("since", String(opts.since));
    const qs = params.toString();
    return request<ChatView>(
      "GET",
      `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/chat${qs ? `?${qs}` : ""}`,
    );
  },
  postChatMessage: (loop: string, n: number, text: string) =>
    request<ChatMessageView>(
      "POST",
      `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/chat/messages`,
      { text },
    ),

  // Repo-scoped chats (issue #1023): a private conversation attached to the
  // repository rather than to a forge issue. Creating one never opens an issue.
  listRepoChats: (loop: string) =>
    request<RepoChatList>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/chats`),
  createRepoChat: (loop: string) =>
    request<RepoChatView>(
      "POST",
      `/api/v1/loops/${encodeURIComponent(loop)}/chats`,
    ),
  getRepoChat: (loop: string, chatId: string, opts?: { since?: number }) => {
    const params = new URLSearchParams();
    if (opts?.since != null) params.set("since", String(opts.since));
    const qs = params.toString();
    return request<RepoChatView>(
      "GET",
      `/api/v1/loops/${encodeURIComponent(loop)}/chats/${encodeURIComponent(chatId)}${qs ? `?${qs}` : ""}`,
    );
  },
  postRepoChatMessage: (loop: string, chatId: string, text: string) =>
    request<ChatMessageView>(
      "POST",
      `/api/v1/loops/${encodeURIComponent(loop)}/chats/${encodeURIComponent(chatId)}/messages`,
      { text },
    ),

  listRepos: () => request<RepoConfigView[]>("GET", "/api/v1/repos"),
  // listKnownUsernames returns the union of usernames + botUsernames
  // configured on every repo sharing repoURL's forge base — the checklist
  // seed for AddRepo (issue #885).
  listKnownUsernames: (repoURL: string) =>
    request<KnownUsernamesView>(
      "GET",
      `/api/v1/known-usernames?repoURL=${encodeURIComponent(repoURL)}`,
    ),
  createRepo: (body: RepoCreate) =>
    request<RepoConfigView>("POST", "/api/v1/repos", body),
  getRepo: (name: string) =>
    request<RepoConfigView>("GET", `/api/v1/repos/${encodeURIComponent(name)}`),
  deleteRepo: (name: string) =>
    request<void>("DELETE", `/api/v1/repos/${encodeURIComponent(name)}`),
  updateRepoIdentity: (name: string, body: RepoIdentityUpdate) =>
    request<RepoConfigView>(
      "PATCH", `/api/v1/repos/${encodeURIComponent(name)}/identity`, body),
  updateRepoAlerts: (name: string, body: RepoAlertsUpdate) =>
    request<RepoConfigView>(
      "PATCH", `/api/v1/repos/${encodeURIComponent(name)}/alerts`, body),
  getRepoAcpxConfig: (name: string) =>
    request<RepoAcpxConfigView>(
      "GET", `/api/v1/repos/${encodeURIComponent(name)}/acpx-config`),
  updateRepoAcpxConfig: (name: string, body: RepoAcpxConfigUpdate) =>
    request<RepoConfigView>(
      "PATCH", `/api/v1/repos/${encodeURIComponent(name)}/acpx-config`, body),
  updateRepoInfra: (name: string, body: RepoInfraUpdate) =>
    request<RepoConfigView>(
      "PATCH", `/api/v1/repos/${encodeURIComponent(name)}/infra`, body),
  updateRepoWebhook: (name: string, body: RepoWebhookUpdate) =>
    request<RepoConfigView>(
      "PATCH", `/api/v1/repos/${encodeURIComponent(name)}/webhook`, body),
  listRepoPrompts: (name: string) =>
    request<PromptView[]>("GET", `/api/v1/repos/${encodeURIComponent(name)}/prompts`),
  getRepoPrompt: (name: string, prompt: string) =>
    request<PromptView>(
      "GET",
      `/api/v1/repos/${encodeURIComponent(name)}/prompts/${encodeURIComponent(prompt)}`,
    ),
  updateRepoPrompt: (name: string, prompt: string, body: PromptUpdate) =>
    request<PromptView>(
      "PUT",
      `/api/v1/repos/${encodeURIComponent(name)}/prompts/${encodeURIComponent(prompt)}`,
      body,
    ),
  // IDE workspaces of a repo's loop (#1516 B1). Creating returns at once;
  // readiness shows up in later listRepoWorkspaces calls.
  listRepoWorkspaces: (name: string) =>
    request<Workspace[]>("GET", `/api/v1/repos/${encodeURIComponent(name)}/workspaces`),
  createRepoWorkspace: (name: string, body: WorkspaceCreate) =>
    request<Workspace>("POST", `/api/v1/repos/${encodeURIComponent(name)}/workspaces`, body),
  // Pause / resume a workspace (#1551); its PVC keeps the state.
  suspendRepoWorkspace: (name: string, workspace: string) =>
    request<undefined>(
      "POST",
      `/api/v1/repos/${encodeURIComponent(name)}/workspaces/${encodeURIComponent(workspace)}/suspend`,
    ),
  resumeRepoWorkspace: (name: string, workspace: string) =>
    request<undefined>(
      "POST",
      `/api/v1/repos/${encodeURIComponent(name)}/workspaces/${encodeURIComponent(workspace)}/resume`,
    ),
  deleteRepoWorkspace: (name: string, workspace: string) =>
    request<undefined>(
      "DELETE",
      `/api/v1/repos/${encodeURIComponent(name)}/workspaces/${encodeURIComponent(workspace)}`,
    ),
  // The caller's SSH public keys; a new workspace authorizes its owner's
  // keys (#1516 B2).
  listSSHKeys: () => request<SSHKey[]>("GET", "/api/v1/ssh-keys"),
  addSSHKey: (key: string) => request<SSHKey>("POST", "/api/v1/ssh-keys", { key }),
  deleteSSHKey: (id: string) =>
    request<undefined>("DELETE", `/api/v1/ssh-keys/${encodeURIComponent(id)}`),
  // Device login of `agentloop login` (#1516 B4); hand-written routes.
  lookupCLILogin: (userCode: string) =>
    request<CLILoginDetails>("POST", "/api/v1/cli-login/lookup", { userCode }),
  decideCLILogin: (userCode: string, approve: boolean) =>
    request<CLILoginDecision>("POST", "/api/v1/cli-login/decide", { userCode, approve }),
  // Mints a token for `agentloop ssh-proxy`: the ssh scope only opens the
  // tunnel to the caller's own workspaces.
  createSSHToken: (expiresInSeconds: number) =>
    request<TokenCreated>("POST", "/api/v1/tokens", {
      name: `ssh-proxy ${new Date().toISOString().slice(0, 10)}`,
      scopes: ["ssh"],
      expiresInSeconds,
    }),
  // deleteRepoPrompt returns the reset prompt (200) for built-in names and
  // no body (204) for custom names — the caller inspects the return to decide.
  deleteRepoPrompt: (name: string, prompt: string) =>
    request<PromptView | undefined>(
      "DELETE",
      `/api/v1/repos/${encodeURIComponent(name)}/prompts/${encodeURIComponent(prompt)}`,
    ),

  // Claude subscription reconnect (internal/webui/claudeauth.go). getClaudeAuth
  // powers the banner/page; startClaudeAuth drives `claude auth login
  // --claudeai` and returns the authorize URL; submitClaudeAuthCode completes
  // the flow by writing a fresh .credentials.json.
  getClaudeAuth: () => request<ClaudeAuthStatus>("GET", "/api/v1/claude-auth"),
  startClaudeAuth: () => request<{ url: string }>("POST", "/api/v1/claude-auth/start"),
  submitClaudeAuthCode: (code: string) =>
    request<ClaudeAuthStatus>("POST", "/api/v1/claude-auth/code", { code }),

  // Long-lived setup-token auth (internal/webui/claudesetuptoken.go), the
  // EXPERIMENTAL alternative to the flow above: the operator runs
  // `claude setup-token` wherever they have a browser and pastes the result
  // here, which switches the fleet onto a ~1-year credential. expiresAt is
  // optional (YYYY-MM-DD or RFC3339); blank records the labelled one-year
  // estimate. Both calls 404 unless the daemon opted in, so gate the UI on
  // ClaudeAuthStatus.setupTokenEnabled rather than discovering it from a
  // failed request.
  setClaudeSetupToken: (token: string, expiresAt: string) =>
    request<ClaudeAuthStatus>("POST", "/api/v1/claude-auth/setup-token", {
      token,
      expiresAt,
    }),
  removeClaudeSetupToken: () =>
    request<ClaudeAuthStatus>("DELETE", "/api/v1/claude-auth/setup-token"),

  // Minting a setup-token from the daemon instead of pasting one
  // (internal/webui/claudesetuptokenmint.go). Same two-step shape as the
  // reconnect flow — start returns the authorize URL, then the pasted code
  // completes it — but it drives `claude setup-token`, so the operator needs no
  // claude binary of their own and the stored expiry comes from the CLI rather
  // than from an estimate. Behind the same experimental gate as the paste calls.
  startClaudeSetupTokenMint: () =>
    request<{ url: string }>("POST", "/api/v1/claude-auth/setup-token/start"),
  submitClaudeSetupTokenMintCode: (code: string) =>
    request<ClaudeAuthStatus>("POST", "/api/v1/claude-auth/setup-token/code", {
      code,
    }),

  // Gemini reconnect (internal/webui/geminiauth.go). getGeminiAuth powers the
  // page; setGeminiAuthKey stores + validates a pasted AI Studio API key;
  // disconnectGeminiAuth removes it.
  getGeminiAuth: () => request<GeminiAuthStatus>("GET", "/api/v1/gemini-auth"),
  setGeminiAuthKey: (apiKey: string) =>
    request<GeminiAuthStatus>("POST", "/api/v1/gemini-auth/key", { apiKey }),
  disconnectGeminiAuth: () =>
    request<GeminiAuthStatus>("POST", "/api/v1/gemini-auth/disconnect"),

  // Anthropic-quota banner (internal/webui/agentquota.go). Powers the global
  // "agent hit the limit" banner in App.svelte (issue #909).
  getAgentQuota: () => request<AgentQuotaStatus>("GET", "/api/v1/agent-quota"),

  // Parked-review-lane banner (internal/webui/reviewhold.go). Powers the global
  // "review lane parked — the reviewing agent cannot start" banner in
  // App.svelte.
  getReviewHolds: () =>
    request<ReviewHoldStatus>("GET", "/api/v1/review-holds"),

  // Forge-token health banner (internal/webui/forgetoken.go). Powers the global
  // "forge token unauthorized / expiring soon" banner in App.svelte (issue #973).
  getForgeAuth: () => request<ForgeAuthStatus>("GET", "/api/v1/forge-auth"),

  logout: () => request<void>("POST", "/logout"),

  // WebAuthn passkey endpoints. The begin/finish payloads are the standard
  // PublicKeyCredentialCreationOptions / RequestOptions JSON shape (binary
  // fields base64url-encoded); the ceremony glue lives in routes/Login.svelte.
  registerBegin: (req: { username: string; displayName: string }) =>
    request<{ publicKey: PublicKeyCredentialCreationOptionsJSON }>(
      "POST", "/auth/register/begin", req),
  registerFinish: (cred: PublicKeyCredentialAttestationJSON) =>
    request<{ status: string }>("POST", "/auth/register/finish", cred),
  loginBegin: () =>
    request<{ publicKey: PublicKeyCredentialRequestOptionsJSON }>(
      "POST", "/auth/login/begin", {}),
  loginFinish: (cred: PublicKeyCredentialAssertionJSON) =>
    request<{ status: string }>("POST", "/auth/login/finish", cred),
};

// PublicKeyCredentialCreationOptionsJSON mirrors what /auth/register/begin
// returns. Only the fields the SPA actually touches are typed; the rest are
// passed through to navigator.credentials.create() unchanged.
export interface PublicKeyCredentialCreationOptionsJSON {
  challenge: string;
  user: { id: string; name: string; displayName: string };
  rp: { id?: string; name: string };
  pubKeyCredParams: { type: "public-key"; alg: number }[];
  timeout?: number;
  excludeCredentials?: { type: "public-key"; id: string; transports?: string[] }[];
  authenticatorSelection?: Record<string, unknown>;
  attestation?: string;
  extensions?: Record<string, unknown>;
}

export interface PublicKeyCredentialRequestOptionsJSON {
  challenge: string;
  timeout?: number;
  rpId?: string;
  allowCredentials?: { type: "public-key"; id: string; transports?: string[] }[];
  userVerification?: string;
  extensions?: Record<string, unknown>;
}

export interface PublicKeyCredentialAttestationJSON {
  id: string;
  rawId: string;
  type: "public-key";
  response: { clientDataJSON: string; attestationObject: string };
  authenticatorAttachment?: string;
  clientExtensionResults?: Record<string, unknown>;
}

export interface PublicKeyCredentialAssertionJSON {
  id: string;
  rawId: string;
  type: "public-key";
  response: {
    clientDataJSON: string;
    authenticatorData: string;
    signature: string;
    userHandle?: string;
  };
  authenticatorAttachment?: string;
  clientExtensionResults?: Record<string, unknown>;
}
