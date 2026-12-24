// Typed client for the control plane API, reached through the console host
// (/api/... is forwarded by the router on behalf of the signed-in user).

export type AppInfo = {
  name: string;
  url: string;
  current?: string;
  pending?: string;
  running: boolean;
  restarts: number;
  replicas?: number;
  unschedulable?: string;
  asleep?: boolean;
  sleep_after?: string;
  last_active?: string;
  instances?: InstanceInfo[];
  releases?: ReleaseBrief[];
};

export type InstanceInfo = { id: string; node: string; release: string; state: string; restarts: number; error?: string };

export type ReleaseBrief = { id: string; status: ReleaseStatus; error?: string };
export type ReleaseStatus = "building" | "starting" | "live" | "failed" | "superseded";

export type NodeInfo = { name: string; addr: string; alive: boolean; capacity_mb: number; used_mb: number; copies: number; last_seen: string };

export type Diagnosis = { healthy: boolean; summary: string; findings: { problem: string; evidence?: string; fix: string }[] };

export type Grant = { relation: Role | string; subject: string };
export type Role = "owner" | "editor" | "viewer";

export type SecretInfo = { name: string; updated: string; by: string };

export type AuditEvent = { time: string; app: string; actor?: string; action: string; detail?: string };

export type LogEntry = { seq: number; time: string; stream: "stdout" | "stderr" | "system"; release?: string; line: string };

export type MetricsPoint = {
  t: string;
  requests: number;
  rps: number;
  errors: number;
  error_rate: number;
  p50_ms?: number;
  p95_ms?: number;
  p99_ms?: number;
};
export type SLO = { availability: number; latency_ms: number; latency_target: number };
export type SLIReport = { objective: number; good: number; total: number; actual?: number; burn_rates: Record<string, number> };
export type Alert = { app: string; sli: string; rule: string; since: string; burn_rate: number };
export type MetricsReport = {
  window: string;
  step: string;
  points: MetricsPoint[];
  totals: MetricsPoint;
  slo: SLO;
  slis: { availability: SLIReport; latency: SLIReport };
  alerts: Alert[];
  history: string;
};

export class ApiError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (method !== "GET") {
    headers["X-Haven-CSRF"] = "1"; // required by the router for every change
  }
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  const res = await fetch("/api" + path, {
    method,
    headers,
    credentials: "same-origin",
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 401) {
    // The session expired: start a fresh sign-in, then come back here.
    window.location.assign(window.location.href);
    throw new ApiError(401, "Signing you in again…");
  }
  if (res.status === 204) {
    return undefined as T;
  }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new ApiError(res.status, (data as { error?: string }).error ?? res.statusText);
  }
  return data as T;
}

const app = (name: string) => "/v1/apps/" + encodeURIComponent(name);

export const api = {
  whoami: () => call<{ email: string }>("GET", "/v1/whoami"),
  apps: async () => (await call<{ apps: AppInfo[] }>("GET", "/v1/apps")).apps,
  app: (name: string) => call<AppInfo>("GET", app(name)),
  deleteApp: (name: string) => call<void>("DELETE", app(name)),
  buildLog: async (name: string, release: string) => {
    const res = await fetch(`/api${app(name)}/releases/${encodeURIComponent(release)}/log`, { credentials: "same-origin" });
    if (!res.ok) throw new ApiError(res.status, res.statusText);
    return res.text();
  },
  logs: async (name: string, q: { limit?: number; grep?: string; since?: string } = {}) => {
    const p = new URLSearchParams();
    if (q.limit) p.set("limit", String(q.limit));
    if (q.grep) p.set("q", q.grep);
    if (q.since) p.set("since", q.since);
    return (await call<{ entries: LogEntry[]; next: number }>("GET", `${app(name)}/logs?${p}`)).entries;
  },
  logStreamURL: (name: string, grep?: string) =>
    `/api${app(name)}/logs?follow=1&limit=200${grep ? "&q=" + encodeURIComponent(grep) : ""}`,
  access: async (name: string) => (await call<{ grants: Grant[] }>("GET", `${app(name)}/access`)).grants,
  changeAccess: async (name: string, grant: Grant[], revoke: Grant[]) =>
    (await call<{ grants: Grant[] }>("POST", `${app(name)}/access`, { grant, revoke })).grants,
  secrets: async (name: string) => (await call<{ secrets: SecretInfo[] }>("GET", `${app(name)}/secrets`)).secrets,
  setSecrets: async (name: string, set: Record<string, string>, unset: string[] = []) =>
    (await call<{ secrets: SecretInfo[] }>("POST", `${app(name)}/secrets`, { set, unset })).secrets,
  metrics: (name: string, window: string) =>
    call<MetricsReport>("GET", `${app(name)}/metrics?window=${encodeURIComponent(window)}`),
  diagnosis: (name: string) => call<Diagnosis>("GET", `${app(name)}/diagnosis`),
  nodes: async () => (await call<{ nodes: NodeInfo[] }>("GET", "/v1/nodes")).nodes,
  scale: (name: string, replicas: number) => call<AppInfo>("POST", `${app(name)}/scale`, { replicas }),
  sleep: (name: string, after: "now" | "never" | "default" | string) => call<AppInfo>("POST", `${app(name)}/sleep`, { after }),
  wake: (name: string) => call<AppInfo>("POST", `${app(name)}/wake`, {}),
  audit: async (name: string) => (await call<{ events: AuditEvent[] }>("GET", `${app(name)}/audit`)).events,
};

// What people type when sharing, and what the API lists, as plain words.
export function describeSubject(subject: string): string {
  if (subject === "user:*") return "Anyone signed in";
  if (subject.startsWith("user:")) return subject.slice(5);
  if (subject.startsWith("domain:")) return "Anyone @" + subject.slice(7);
  if (subject.startsWith("group:")) return "Group " + subject.slice(6).replace("#member", "");
  return subject;
}

export function subjectFromInput(who: string): string {
  const w = who.trim();
  if (w.toLowerCase() === "anyone") return "anyone";
  return w;
}
