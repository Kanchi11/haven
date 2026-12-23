import { api } from "../api";
import { useAsync } from "../hooks";
import { Empty, ErrorNote, Loading, Meter, Stat, ago } from "../components/ui";

export function NodesPage() {
  const nodes = useAsync("nodes", () => api.nodes());
  const list = nodes.data ?? [];
  const alive = list.filter((n) => n.alive);
  const used = alive.reduce((s, n) => s + n.used_mb, 0);
  const total = alive.reduce((s, n) => s + n.capacity_mb, 0);
  return (
    <section>
      <div className="page-head">
        <h1>Machines</h1>
        <button type="button" className="ghost" onClick={nodes.reload}>
          Refresh
        </button>
      </div>
      <p className="lede">The machines that run app copies. The scheduler places each copy where memory is free, and moves copies off a machine that stops answering.</p>
      <ErrorNote error={nodes.error} />
      {nodes.loading && !nodes.data && <Loading />}
      {nodes.data && list.length === 0 && (
        <Empty>
          <p>No machine has joined yet. Start an agent on one: it joins with the node token.</p>
        </Empty>
      )}
      {list.length > 0 && (
        <>
          <div className="stats" aria-label="Summary">
            <Stat label="machines up" value={`${alive.length} / ${list.length}`} tone={alive.length < list.length ? "bad" : "ok"} />
            <Stat label="copies" value={list.reduce((s, n) => s + n.copies, 0)} />
            <Stat label="memory placed" value={total ? `${Math.round((used / total) * 100)}%` : "–"} />
          </div>
          <table>
            <thead>
              <tr>
                <th scope="col">Machine</th>
                <th scope="col">State</th>
                <th scope="col">Memory placed</th>
                <th scope="col">Copies</th>
                <th scope="col">Last heard</th>
              </tr>
            </thead>
            <tbody>
              {list.map((n) => (
                <tr key={n.name}>
                  <td>
                    <strong>{n.name}</strong>
                    <div className="muted small">{n.addr}</div>
                  </td>
                  <td>
                    <span className={`badge ${n.alive ? "badge-running" : "badge-failed"}`}>{n.alive ? "up" : "gone"}</span>
                  </td>
                  <td>
                    <Meter used={n.used_mb} total={n.capacity_mb} unit="MB" />
                  </td>
                  <td>{n.copies}</td>
                  <td title={n.last_seen}>{ago(n.last_seen)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
    </section>
  );
}
