import { Link, useParams } from "react-router";
import { api } from "../api";
import { useAsync } from "../hooks";
import { ErrorNote, Loading, StatusBadge, appState, safeHref } from "../components/ui";
import { Overview } from "./tabs/Overview";
import { Logs } from "./tabs/Logs";
import { Sharing } from "./tabs/Sharing";
import { Secrets } from "./tabs/Secrets";
import { Audit } from "./tabs/Audit";
import { Metrics } from "./tabs/Metrics";

const tabs = [
  { id: "", label: "Overview" },
  { id: "metrics", label: "Metrics" },
  { id: "logs", label: "Logs" },
  { id: "sharing", label: "Sharing" },
  { id: "secrets", label: "Secrets" },
  { id: "audit", label: "Audit" },
] as const;

export function AppPage() {
  const { name = "", tab = "" } = useParams();
  const info = useAsync("app/" + name, () => api.app(name));
  const base = `/apps/${encodeURIComponent(name)}`;
  return (
    <section>
      <p>
        <Link to="/" className="back">
          ← All apps
        </Link>
      </p>
      <div className="app-head">
        <h1>{name}</h1>
        {info.data && <StatusBadge status={appState(info.data)} />}
        {safeHref(info.data?.url) && (
          <a className="button" href={safeHref(info.data?.url)} target="_blank" rel="noopener noreferrer">
            Open app
          </a>
        )}
      </div>
      <ErrorNote error={info.error} />
      {info.loading && !info.data && <Loading />}
      {info.data && (
        <>
          <nav className="tabs" aria-label="App sections">
            {tabs.map((t) => (
              <Link key={t.id} to={t.id ? `${base}/${t.id}` : base} aria-current={tab === t.id ? "page" : undefined}>
                {t.label}
              </Link>
            ))}
          </nav>
          {tab === "" && <Overview info={info.data} onChange={info.reload} />}
          {tab === "metrics" && <Metrics app={name} />}
          {tab === "logs" && <Logs app={name} />}
          {tab === "sharing" && <Sharing app={name} />}
          {tab === "secrets" && <Secrets app={name} />}
          {tab === "audit" && <Audit app={name} />}
        </>
      )}
    </section>
  );
}
