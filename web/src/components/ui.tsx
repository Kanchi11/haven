import { useState, type ReactNode } from "react";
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

// ago says how long ago a time was, in words ("3 min ago").
export function ago(iso: string, now = Date.now()): string {
  const t = new Date(iso).getTime();
  if (isNaN(t)) return iso;
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  if (s < 86400) return `${Math.round(s / 3600)} h ago`;
  return `${Math.round(s / 86400)} d ago`;
}

// Stat is one number with its label, for summary rows.
export function Stat({ label, value, tone }: { label: string; value: ReactNode; tone?: "ok" | "warn" | "bad" }) {
  return (
    <div className={`stat${tone ? " stat-" + tone : ""}`}>
      <span className="stat-value">{value}</span>
      <span className="stat-label">{label}</span>
    </div>
  );
}

// Meter shows how full something is, with the numbers in words for
// screen readers and anyone who prefers them.
export function Meter({ used, total, unit }: { used: number; total: number; unit: string }) {
  const pct = total > 0 ? Math.min(100, Math.round((used / total) * 100)) : 0;
  const tone = pct >= 90 ? "bad" : pct >= 70 ? "warn" : "ok";
  return (
    <div className="meter-wrap">
      <div className="meter" role="meter" aria-valuemin={0} aria-valuemax={total} aria-valuenow={used} aria-label={`${used} of ${total} ${unit} used`}>
        <span className={`meter-fill meter-${tone}`} style={{ width: `${pct}%` }} />
      </div>
      <span className="meter-text">
        {used} / {total} {unit}
      </span>
    </div>
  );
}

// Command shows a command with a button that copies it.
export function Command({ children }: { children: string }) {
  const [copied, setCopied] = useState(false);
  async function copy() {
    try {
      await navigator.clipboard.writeText(children);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      // No clipboard (an insecure page, or denied): the text is there to select.
    }
  }
  return (
    <div className="command">
      <pre>{children}</pre>
      <button type="button" className="ghost" onClick={copy} aria-label={`Copy: ${children}`}>
        {copied ? "Copied" : "Copy"}
      </button>
    </div>
  );
}
