import { useState } from "react";
import { useAsync } from "../../hooks";
import { useNavigate } from "react-router";
import { api, type AppInfo } from "../../api";
import { ErrorNote, StatusBadge, isForbidden } from "../../components/ui";

// WhatsWrong shows Haven's diagnosis of a failing app: each problem, the
// log line that shows it, and what to change.
function WhatsWrong({ app }: { app: string }) {
  const d = useAsync("diagnosis/" + app, () => api.diagnosis(app));
  if (isForbidden(d.error) || !d.data || d.data.healthy) return null;
  return (
    <section className="panel diagnosis" aria-labelledby="diag-title">
      <h2 id="diag-title">What's wrong</h2>
      <ol>
        {d.data.findings.map((f, i) => (
          <li key={i}>
            <strong>{f.problem}</strong>
            {f.evidence && <pre className="evidence">{f.evidence}</pre>}
            <p>
              <span className="muted">Fix: </span>
              {f.fix}
            </p>
          </li>
        ))}
      </ol>
    </section>
  );
}

// Controls changes how many copies run and when the app sleeps. People who
// may only view the app get a 403 from the API, shown in words.
function Controls({ info, onChange }: { info: AppInfo; onChange: () => void }) {
  const [copies, setCopies] = useState(info.replicas ?? 1);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<Error>();
  const [done, setDone] = useState("");

  async function act(what: string, fn: () => Promise<unknown>) {
    setBusy(true);
    setError(undefined);
    setDone("");
    try {
      await fn();
      setDone(what);
      onChange();
    } catch (e) {
      setError(e as Error);
    } finally {
      setBusy(false);
    }
  }

  const sleepChoice = info.sleep_after === "never" ? "never" : "default";
  return (
    <section className="panel" aria-labelledby="controls-title">
      <h2 id="controls-title">Controls</h2>
      <div className="controls">
        <form
          className="row"
          onSubmit={(e) => {
            e.preventDefault();
            act(`Copies set to ${copies}`, () => api.scale(info.name, copies));
          }}
        >
          <label className="inline">
            Copies
            <input type="number" min={1} max={20} value={copies} onChange={(e) => setCopies(Number(e.target.value))} className="narrow" />
          </label>
          <button type="submit" disabled={busy || copies === (info.replicas ?? 1)}>
            Apply
          </button>
        </form>
        <div className="row">
          {info.asleep ? (
            <button type="button" disabled={busy} onClick={() => act("Waking up", () => api.wake(info.name))}>
              Wake now
            </button>
          ) : (
            <button type="button" className="ghost" disabled={busy || !info.current} onClick={() => act("Put to sleep", () => api.sleep(info.name, "now"))}>
              Sleep now
            </button>
          )}
          <label className="inline">
            Sleep when idle
            <select
              value={sleepChoice}
              disabled={busy}
              onChange={(e) => act(e.target.value === "never" ? "Will not sleep" : "Sleeps when idle", () => api.sleep(info.name, e.target.value))}
            >
              <option value="default">yes</option>
              <option value="never">never</option>
            </select>
          </label>
        </div>
      </div>
      {isForbidden(error) ? (
        <p className="muted">Only the app's owners and editors can change these.</p>
      ) : (
        <ErrorNote error={error} />
      )}
      {done && (
        <p className="ok-note" role="status">
          {done}.
        </p>
      )}
    </section>
  );
}

export function Overview({ info, onChange }: { info: AppInfo; onChange: () => void }) {
  const [log, setLog] = useState<{ id: string; text: string }>();
  const [error, setError] = useState<Error>();
  const [confirm, setConfirm] = useState("");
  const navigate = useNavigate();

  async function showLog(id: string) {
    setError(undefined);
    try {
      setLog({ id, text: await api.buildLog(info.name, id) });
    } catch (e) {
      setError(e as Error);
    }
  }

  async function remove() {
    try {
      await api.deleteApp(info.name);
      navigate("/");
    } catch (e) {
      setError(e as Error);
    }
  }

  return (
    <div className="stack">
      <dl className="facts">
        <dt>Current release</dt>
        <dd>{info.current ?? "none yet"}</dd>
        <dt>Copies wanted</dt>
        <dd>{info.asleep ? "0 (asleep: the next request wakes it)" : (info.replicas ?? 1)}</dd>
        <dt>Sleeps after</dt>
        <dd>{info.sleep_after === "never" ? "never" : `${info.sleep_after ?? "15m0s"} without requests`}</dd>
        <dt>Restarts after crashes</dt>
        <dd>{info.restarts}</dd>
      </dl>
      {(info.releases?.[0]?.status === "failed" || info.restarts > 0 || info.unschedulable) && <WhatsWrong app={info.name} />}
      <Controls info={info} onChange={onChange} />
      {info.unschedulable && (
        <p className="error" role="alert">
          Cannot place a copy: {info.unschedulable}
        </p>
      )}

      <h2>Copies</h2>
      <table>
        <thead>
          <tr>
            <th scope="col">Copy</th>
            <th scope="col">Machine</th>
            <th scope="col">Release</th>
            <th scope="col">State</th>
            <th scope="col">Restarts</th>
          </tr>
        </thead>
        <tbody>
          {(info.instances ?? []).map((i) => (
            <tr key={i.id}>
              <td>
                <code>{i.id}</code>
              </td>
              <td>{i.node}</td>
              <td>
                <code>{i.release}</code>
              </td>
              <td title={i.error}>{i.state}</td>
              <td>{i.restarts}</td>
            </tr>
          ))}
        </tbody>
      </table>

      <h2>Releases</h2>
      <ErrorNote error={error} />
      <table>
        <thead>
          <tr>
            <th scope="col">Release</th>
            <th scope="col">Status</th>
            <th scope="col">Problem</th>
            <th scope="col">
              <span className="visually-hidden">Build log</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {(info.releases ?? []).map((r) => (
            <tr key={r.id}>
              <td>
                <code>{r.id}</code>
              </td>
              <td>
                <StatusBadge status={r.status} />
              </td>
              <td className="muted">{r.error}</td>
              <td>
                <button type="button" className="link" onClick={() => showLog(r.id)}>
                  Build log
                </button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {log && (
        <section aria-label={`Build log for ${log.id}`}>
          <h3>
            Build log <code>{log.id}</code>
          </h3>
          <pre className="log">{log.text || "(empty)"}</pre>
        </section>
      )}

      <details className="danger">
        <summary>Delete this app</summary>
        <p>This stops the app and deletes its releases, data, secrets, logs and sharing. It cannot be undone.</p>
        <label>
          Type <code>{info.name}</code> to confirm
          <input value={confirm} onChange={(e) => setConfirm(e.target.value)} autoComplete="off" />
        </label>
        <button type="button" className="danger" disabled={confirm !== info.name} onClick={remove}>
          Delete {info.name}
        </button>
        <button type="button" className="link" onClick={onChange}>
          Refresh
        </button>
      </details>
    </div>
  );
}
