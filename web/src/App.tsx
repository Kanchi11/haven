import { Link, NavLink, Route, Routes } from "react-router";
import { api } from "./api";
import { useAsync } from "./hooks";
import { AppsPage } from "./pages/AppsPage";
import { AppPage } from "./pages/AppPage";
import { NodesPage } from "./pages/NodesPage";
import { StartPage } from "./pages/StartPage";

const sections = [
  { to: "/", label: "Apps", icon: "▦", end: true },
  { to: "/machines", label: "Machines", icon: "▤", end: false },
  { to: "/start", label: "Get started", icon: "→", end: false },
];

export function App() {
  const me = useAsync("whoami", () => api.whoami());
  return (
    <div className="shell">
      <aside className="sidebar">
        <Link to="/" className="brand">
          <span className="brand-mark" aria-hidden="true" />
          Haven
        </Link>
        <nav aria-label="Sections">
          {sections.map((s) => (
            <NavLink key={s.to} to={s.to} end={s.end}>
              <span className="nav-icon" aria-hidden="true">
                {s.icon}
              </span>
              {s.label}
            </NavLink>
          ))}
        </nav>
        <div className="account">
          {me.data && (
            <span className="who" title={me.data.email}>
              {me.data.email}
            </span>
          )}
          <a href="/_haven/logout">Sign out</a>
        </div>
      </aside>
      <main>
        <Routes>
          <Route path="/" element={<AppsPage />} />
          <Route path="/machines" element={<NodesPage />} />
          <Route path="/start" element={<StartPage />} />
          <Route path="/apps/:name" element={<AppPage />} />
          <Route path="/apps/:name/:tab" element={<AppPage />} />
          <Route
            path="*"
            element={
              <p>
                Page not found. <Link to="/">Back to your apps</Link>
              </p>
            }
          />
        </Routes>
      </main>
    </div>
  );
}
