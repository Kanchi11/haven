import { Link } from "react-router";
import { api } from "../api";
import { useAsync } from "../hooks";
import { Empty, ErrorNote, Loading, StatusBadge, safeHref } from "../components/ui";

export function AppsPage() {
  const apps = useAsync("apps", () => api.apps());
  return (
    <section>
      <h1>Your apps</h1>
      <ErrorNote error={apps.error} />
      {apps.loading && !apps.data && <Loading />}
      {apps.data && apps.data.length === 0 && (
        <Empty>
          <p>No apps yet. Deploy one from a folder:</p>
          <pre>haven deploy path/to/app</pre>
        </Empty>
      )}
      {apps.data && apps.data.length > 0 && (
        <table>
          <thead>
            <tr>
              <th scope="col">App</th>
              <th scope="col">State</th>
              <th scope="col">Restarts</th>
              <th scope="col">Address</th>
            </tr>
          </thead>
          <tbody>
            {apps.data.map((a) => (
              <tr key={a.name}>
                <td>
                  <Link to={`/apps/${encodeURIComponent(a.name)}`}>{a.name}</Link>
                </td>
                <td>
                  <StatusBadge status={a.running ? "running" : "stopped"} />
                </td>
                <td>{a.restarts}</td>
                <td>
                  {safeHref(a.url) ? (
                    <a href={safeHref(a.url)} target="_blank" rel="noopener noreferrer">
                      {a.url}
                    </a>
                  ) : (
                    a.url
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
