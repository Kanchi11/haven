import type { ReactNode } from "react";
import type { ReleaseStatus } from "../api";

// safeHref only allows web links: a URL from the API must never become a
// javascript: link.
export function safeHref(url: string | undefined): string | undefined {
  return url && /^https?:\/\//i.test(url) ? url : undefined;
}

export type AppState = "running" | "stopped" | "asleep";

export function appState(a: { running: boolean; asleep?: boolean }): AppState {
  return a.asleep ? "asleep" : a.running ? "running" : "stopped";
}

export function StatusBadge({ status }: { status: ReleaseStatus | AppState }) {
  return <span className={`badge badge-${status}`}>{status}</span>;
}

// NeedsRole explains a 403 in words instead of showing the raw error.
export function NeedsRole({ what }: { what: string }) {
  return (
    <p className="empty">
      Only the app's owners and editors can see {what}. Ask an owner to make you an editor if you need it.
    </p>
  );
}

export function isForbidden(error?: Error): boolean {
  return (error as { status?: number } | undefined)?.status === 403;
}

export function ErrorNote({ error }: { error?: Error }) {
  if (!error) return null;
  return (
    <p className="error" role="alert">
      {error.message}
    </p>
  );
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="empty">{children}</div>;
}

export function Loading() {
  return (
    <p className="muted" aria-live="polite">
      Loading…
    </p>
  );
}

export function when(iso: string): string {
  const d = new Date(iso);
  return isNaN(d.getTime()) ? iso : d.toLocaleString();
}
