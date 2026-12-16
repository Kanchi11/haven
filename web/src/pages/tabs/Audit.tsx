import { api } from "../../api";
import { useAsync } from "../../hooks";
import { Empty, ErrorNote, Loading, NeedsRole, isForbidden, when } from "../../components/ui";

export function Audit({ app }: { app: string }) {
  const events = useAsync("audit/" + app, () => api.audit(app));
  if (isForbidden(events.error)) return <NeedsRole what="its audit trail" />;
  return (
    <div className="stack">
      <ErrorNote error={events.error} />
      {events.loading && !events.data && <Loading />}
      {events.data && events.data.length === 0 && <Empty>Nothing recorded yet.</Empty>}
      {events.data && events.data.length > 0 && (
        <table>
          <thead>
            <tr>
              <th scope="col">When</th>
              <th scope="col">Who</th>
              <th scope="col">What</th>
              <th scope="col">Details</th>
            </tr>
          </thead>
          <tbody>
            {[...events.data].reverse().map((e, i) => (
              <tr key={e.time + i}>
                <td>{when(e.time)}</td>
                <td>{e.actor || "Haven"}</td>
                <td>
                  <code>{e.action}</code>
                </td>
                <td>{e.detail}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}
