import { useState } from "react";
import { useNavigate } from "react-router";
import { api, type AppInfo } from "../../api";
import { ErrorNote, StatusBadge } from "../../components/ui";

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
