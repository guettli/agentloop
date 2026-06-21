// Typed fetch wrapper over the v1 API. Every call carries the session cookie
// (credentials: "include") so the passkey session authenticates the request;
// action endpoints additionally resolve the caller's connected forge identity
// server-side (see README "Connect your forge account").

import type { components } from "./index";

type Schemas = components["schemas"];
export type MeView = Schemas["MeView"];
export type ForgeIdentityView = Schemas["ForgeIdentityView"];
export type ForgeConnectRequest = Schemas["ForgeConnectRequest"];
export type DashboardView = Schemas["DashboardView"];
export type LoopView = Schemas["LoopView"];
export type IssueView = Schemas["IssueView"];
export type IssueDetail = Schemas["IssueDetail"];
export type SummaryView = Schemas["SummaryView"];
export type FeedbackReceived = Schemas["FeedbackReceived"];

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

export const api = {
  getMe: () => request<MeView>("GET", "/api/v1/me"),
  connectForge: (req: ForgeConnectRequest) =>
    request<ForgeIdentityView>("PUT", "/api/v1/me/forge", req),
  disconnectForge: () => request<void>("DELETE", "/api/v1/me/forge"),

  getDashboard: () => request<DashboardView>("GET", "/api/v1/dashboard"),
  listLoops: () => request<LoopView[]>("GET", "/api/v1/loops"),
  listIssues: (loop: string) =>
    request<IssueView[]>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/issues`),
  getIssue: (loop: string, n: number) =>
    request<IssueDetail>("GET", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}`),

  transition: (loop: string, n: number, to: string) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/transition`, { to }),
  markUrgent: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/urgent`),
  clearUrgent: (loop: string, n: number) =>
    request<void>("DELETE", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/urgent`),
  comment: (loop: string, n: number, text: string) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/comments`, { body: text }),
  abandon: (loop: string, n: number) =>
    request<void>("POST", `/api/v1/loops/${encodeURIComponent(loop)}/issues/${n}/abandon`),

  logout: () => request<void>("POST", "/logout"),
};
