import { useState } from "react";
import { Link } from "react-router";
import { api, type AppInfo } from "../api";
import { useAsync } from "../hooks";
import { Empty, ErrorNote, Loading, Stat, StatusBadge, appState, safeHref } from "../components/ui";

function problem(a: AppInfo): string | undefined {
  if (a.unschedulable) return "Cannot place a copy: " + a.unschedulable;
  const failed = a.releases?.[0]?.status === "failed" ? a.releases[0] : undefined;
  if (failed) return "Last deploy failed" + (failed.error ? ": " + failed.error : "");
  if (!a.running && !a.asleep && a.current) return "No copy is answering";
  return undefined;
}

export function AppsPage() {
  const apps = useAsync("apps", () => api.apps());
  const [filter, setFilter] = useState("");
  const list = apps.data ?? [];
  const shown = list.filter((a) => a.name.toLowerCase().includes(filter.trim().toLowerCase()));
  const up = list.filter((a) => appState(a) === "running").length;
  const asleep = list.filter((a) => a.asleep).length;
  const troubled = list.filter((a) => problem(a)).length;

  return (
    <section>
      <div className="page-head">
        <h1>Your apps</h1>
        {list.length > 0 && (
          <button type="button" className="ghost" onClick={apps.reload}>
            Refresh
          </button>
        )}
      </div>
      <ErrorNote error={apps.error} />
      {apps.loading && !apps.data && <Loading />}
      {apps.data && list.length === 0 && (
        <Empty>
          <p>No apps yet. Deploy one from a folder:</p>
          <pre>haven deploy path/to/app</pre>
          <p>
            <Link to="/start">How to install the command line tool</Link>
          </p>
        </Empty>
      )}
      {list.length > 0 && (
        <>
          <div className="stats" aria-label="Summary">
            <Stat label="apps" value={list.length} />
            <Stat label="serving" value={up} tone="ok" />
            <Stat label="asleep" value={asleep} />
            <Stat label="need attention" value={troubled} tone={troubled ? "bad" : undefined} />
          </div>
          {list.length > 4 && (
            <label className="search">
              <span className="visually-hidden">Find an app</span>
              <input type="search" placeholder="Find an app…" value={filter} onChange={(e) => setFilter(e.target.value)} />
            </label>
          )}
          <ul className="cards" aria-label="Apps">
            {shown.map((a) => {
              const why = problem(a);
              const href = safeHref(a.url);
              return (
                <li key={a.name} className={`app-card${why ? " has-problem" : ""}`}>
                  <div className="app-card-head">
                    <Link to={`/apps/${encodeURIComponent(a.name)}`} className="app-name">
                      {a.name}
                    </Link>
                    <StatusBadge status={appState(a)} />
                  </div>
                  <p className="app-url">
                    {href ? (
                      <a href={href} target="_blank" rel="noopener noreferrer">
                        {a.url}
                      </a>
                    ) : (
                      a.url
                    )}
                  </p>
                  <dl className="mini-facts">
                    <div>
                      <dt>Copies</dt>
                      <dd>{a.asleep ? 0 : (a.replicas ?? 1)}</dd>
                    </div>
                    <div>
                      <dt>Restarts</dt>
                      <dd>{a.restarts}</dd>
                    </div>
                    <div>
                      <dt>Release</dt>
                      <dd>
                        <code>{a.current ?? "none"}</code>
                      </dd>
                    </div>
                  </dl>
                  {why && (
                    <p className="card-problem" role="status">
                      {why}
                    </p>
                  )}
                </li>
              );
            })}
          </ul>
          {shown.length === 0 && <p className="muted">No app matches “{filter}”.</p>}
        </>
      )}
    </section>
  );
}
