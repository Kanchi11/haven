import { useEffect, useRef, useState } from "react";
import { api, type LogEntry } from "../../api";
import { useAsync } from "../../hooks";
import { ErrorNote, Loading, NeedsRole, isForbidden } from "../../components/ui";

const MAX_LINES = 2000;

// Logs follows the app's output live over server-sent events. The browser's
// EventSource reconnects by itself and resumes after the last line it saw.
// Changing the filter starts a fresh stream (a new Stream component).
export function Logs({ app }: { app: string }) {
  const [filter, setFilter] = useState("");
  const [applied, setApplied] = useState("");
  const [paused, setPaused] = useState(false);
  // EventSource cannot see HTTP status codes and retries forever on a 403,
  // so ask once with a plain request first.
  const allowed = useAsync("logs-access/" + app, () => api.logs(app, { limit: 1 }));
  if (isForbidden(allowed.error)) return <NeedsRole what="its logs" />;
  if (allowed.error) return <ErrorNote error={allowed.error} />;
  if (allowed.loading) return <Loading />;
  return (
    <div className="stack">
      <form
        className="row"
        onSubmit={(e) => {
          e.preventDefault();
          setApplied(filter.trim());
        }}
      >
        <label className="grow">
          <span className="visually-hidden">Show only lines containing</span>
          <input type="search" placeholder="Filter, e.g. error" value={filter} onChange={(e) => setFilter(e.target.value)} />
        </label>
        <button type="submit">Filter</button>
        <button type="button" onClick={() => setPaused((p) => !p)} aria-pressed={paused}>
          {paused ? "Resume scrolling" : "Pause scrolling"}
        </button>
      </form>
      <Stream key={app + "\u0000" + applied} app={app} filter={applied} paused={paused} />
    </div>
  );
}

function Stream({ app, filter, paused }: { app: string; filter: string; paused: boolean }) {
  const [lines, setLines] = useState<LogEntry[]>([]);
  const [state, setState] = useState<"connecting" | "live" | "reconnecting" | "closed">("connecting");
  const box = useRef<HTMLPreElement>(null);
  const stick = useRef(true); // follow the bottom unless the reader scrolled up

  useEffect(() => {
    const es = new EventSource(api.logStreamURL(app, filter));
    es.onopen = () => setState("live");
    es.onerror = () => setState(es.readyState === EventSource.CLOSED ? "closed" : "reconnecting");
    es.onmessage = (ev) => {
      const e = JSON.parse(ev.data) as LogEntry;
      setLines((prev) => {
        const next = prev.length >= MAX_LINES ? prev.slice(prev.length - MAX_LINES + 1) : prev.slice();
        next.push(e);
        return next;
      });
    };
    return () => es.close();
  }, [app, filter]);

  useEffect(() => {
    const el = box.current;
    if (el && stick.current && !paused) el.scrollTop = el.scrollHeight;
  }, [lines, paused]);

  return (
    <>
      <p className={`dot dot-${state}`} aria-live="polite">
        {state}
      </p>
      <pre
        className="log tall"
        ref={box}
        tabIndex={0}
        aria-label="App output"
        onScroll={(e) => {
          const el = e.currentTarget;
          stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
      >
        {lines.length === 0 && <span className="muted">No output yet.</span>}
        {lines.map((l) => (
          <div key={l.seq} className={`line line-${l.stream}`}>
            <span className="time">{new Date(l.time).toLocaleTimeString()}</span> {l.line}
          </div>
        ))}
      </pre>
    </>
  );
}
