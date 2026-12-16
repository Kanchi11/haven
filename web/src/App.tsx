import { Link, Route, Routes } from "react-router";
import { api } from "./api";
import { useAsync } from "./hooks";
import { AppsPage } from "./pages/AppsPage";
import { AppPage } from "./pages/AppPage";

export function App() {
  const me = useAsync("whoami", () => api.whoami());
  return (
    <>
      <header className="topbar">
        <Link to="/" className="brand">
          Haven
        </Link>
        <nav aria-label="Account">
          {me.data && <span className="muted">{me.data.email}</span>}
          <a href="/_haven/logout">Sign out</a>
        </nav>
      </header>
      <main>
        <Routes>
          <Route path="/" element={<AppsPage />} />
          <Route path="/apps/:name" element={<AppPage />} />
          <Route path="/apps/:name/:tab" element={<AppPage />} />
          <Route path="*" element={<p>Page not found. <Link to="/">Back to your apps</Link></p>} />
        </Routes>
      </main>
    </>
  );
}
