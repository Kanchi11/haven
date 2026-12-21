import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { AppsPage } from "./AppsPage";
import { Sharing } from "./tabs/Sharing";
import { Secrets } from "./tabs/Secrets";
import { Audit } from "./tabs/Audit";
import { Logs } from "./tabs/Logs";
import { Metrics, niceMax } from "./tabs/Metrics";

type Handler = (url: string, init?: RequestInit) => unknown;

// routeFetch answers fetch calls from a table of "METHOD path" -> handler.
function routeFetch(routes: Record<string, Handler>) {
  const calls: { key: string; body?: unknown; headers?: Record<string, string> }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const key = `${init?.method ?? "GET"} ${url}`;
      calls.push({ key, body: init?.body ? JSON.parse(init.body as string) : undefined, headers: init?.headers as Record<string, string> });
      const h = routes[key];
      if (!h) return new Response(JSON.stringify({ error: "no route " + key }), { status: 404 });
      return new Response(JSON.stringify(h(url, init)), { status: 200 });
    }),
  );
  return calls;
}

afterEach(() => vi.unstubAllGlobals());

describe("AppsPage", () => {
  it("shows untrusted names as text, never HTML", async () => {
    routeFetch({
      "GET /api/v1/apps": () => ({
        apps: [{ name: '<img src=x onerror="alert(1)">', url: "javascript:alert(1)", running: true, restarts: 0 }],
      }),
    });
    const { container } = render(
      <MemoryRouter>
        <AppsPage />
      </MemoryRouter>,
    );
    expect(await screen.findByText('<img src=x onerror="alert(1)">')).toBeInTheDocument();
    expect(container.querySelector("img")).toBeNull();
    // The javascript: address is shown but not clickable.
    expect(screen.getByText("javascript:alert(1)").closest("a")).toBeNull();
  });

  it("explains how to deploy when there are no apps", async () => {
    routeFetch({ "GET /api/v1/apps": () => ({ apps: [] }) });
    render(
      <MemoryRouter>
        <AppsPage />
      </MemoryRouter>,
    );
    expect(await screen.findByText("haven deploy path/to/app")).toBeInTheDocument();
  });
});

describe("Sharing", () => {
  it("shares with a person and keeps the last owner", async () => {
    let grants = [
      { relation: "owner", subject: "user:kay@x.com" },
      { relation: "viewer", subject: "domain:x.com" },
    ];
    const calls = routeFetch({
      "GET /api/v1/apps/notes/access": () => ({ grants }),
      "POST /api/v1/apps/notes/access": (_u, init) => {
        const body = JSON.parse(init!.body as string);
        grants = [...grants, ...body.grant.map((g: { relation: string; subject: string }) => ({ relation: g.relation, subject: "user:" + g.subject }))];
        return { grants };
      },
    });
    render(
      <MemoryRouter>
        <Routes>
          <Route path="*" element={<Sharing app="notes" />} />
        </Routes>
      </MemoryRouter>,
    );
    expect(await screen.findByText("Anyone @x.com")).toBeInTheDocument();
    const removeButtons = screen.getAllByRole("button", { name: "Remove" });
    expect(removeButtons[0]).toBeDisabled(); // the only owner
    expect(removeButtons[1]).toBeEnabled();

    const user = userEvent.setup();
    await user.type(screen.getByPlaceholderText("sam@company.com"), "sam@x.com");
    await user.click(screen.getByLabelText(/editor/));
    await user.click(screen.getByRole("button", { name: "Share" }));
    await waitFor(() => expect(screen.getByText("sam@x.com")).toBeInTheDocument());
    const post = calls.find((c) => c.key.startsWith("POST"))!;
    expect(post.body).toEqual({ grant: [{ relation: "editor", subject: "sam@x.com" }], revoke: [] });
    expect(post.headers?.["X-Haven-CSRF"]).toBe("1");
  });

  it("tells viewers they cannot see the list", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: "forbidden" }), { status: 403 })));
    render(
      <MemoryRouter>
        <Sharing app="notes" />
      </MemoryRouter>,
    );
    expect(await screen.findByText(/Only the app's owners and editors can see who has access/)).toBeInTheDocument();
  });
});

describe("viewers", () => {
  it("get a plain explanation on every owner-and-editor tab", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: "you need deploy permission on notes; ask its owner" }), { status: 403 })));
    for (const [Tab, what] of [[Secrets, "its secrets"], [Audit, "its audit trail"], [Logs, "its logs"]] as const) {
      const { unmount } = render(
        <MemoryRouter>
          <Tab app="notes" />
        </MemoryRouter>,
      );
      expect(await screen.findByText(new RegExp("can see " + what))).toBeInTheDocument();
      expect(screen.queryByText(/deploy permission/)).toBeNull();
      unmount();
    }
  });
});

describe("Secrets", () => {
  it("never shows values and clears the typed value after saving", async () => {
    const calls = routeFetch({
      "GET /api/v1/apps/notes/secrets": () => ({ secrets: [] }),
      "POST /api/v1/apps/notes/secrets": () => ({ secrets: [{ name: "API_KEY", updated: new Date().toISOString(), by: "kay@x.com" }] }),
    });
    render(
      <MemoryRouter>
        <Secrets app="notes" />
      </MemoryRouter>,
    );
    const user = userEvent.setup();
    await screen.findByText("No secrets yet.");
    const name = screen.getByPlaceholderText("API_KEY");
    const value = screen.getByLabelText("Value");
    expect(value).toHaveAttribute("type", "password");
    await user.type(name, "api_key"); // upper-cased as typed
    await user.type(value, "sk-live-123456");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(value).toHaveValue(""));
    expect(name).toHaveValue("");
    expect(calls.find((c) => c.key.startsWith("POST"))!.body).toEqual({ set: { API_KEY: "sk-live-123456" }, unset: [] });
    expect(document.body.textContent).not.toContain("sk-live-123456");
  });
});

describe("Metrics", () => {
  const point = (t: string, requests: number, errors: number, p99?: number) => ({
    t, requests, rps: requests / 60, errors, error_rate: requests ? errors / requests : 0, p99_ms: p99,
  });
  const report = (alerts: unknown[] = []) => ({
    window: "1h0m0s", step: "1m0s",
    points: [point("2026-12-21T17:00:00Z", 600, 0, 40), point("2026-12-21T17:01:00Z", 0, 0), point("2026-12-21T17:02:00Z", 600, 60, 900)],
    totals: point("2026-12-21T17:00:00Z", 1200, 60, 800),
    slo: { availability: 0.995, latency_ms: 500, latency_target: 0.99 },
    slis: {
      availability: { objective: 0.995, good: 1140, total: 1200, actual: 0.95, burn_rates: { "1h": 10 } },
      latency: { objective: 0.99, good: 1200, total: 1200, actual: 1, burn_rates: { "1h": 0 } },
    },
    alerts, history: "kept in memory",
  });

  it("shows objectives as words, charts and a table, and alerts", async () => {
    routeFetch({
      "GET /api/v1/apps/shop/metrics?window=1h": () =>
        report([{ app: "shop", sli: "availability", rule: "fast", since: "2026-12-21T17:02:00Z", burn_rate: 20 }]),
    });
    render(<Metrics app="shop" />);
    expect(await screen.findByText("Missed")).toBeInTheDocument();
    expect(screen.getByText("Met")).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("Too many requests are failing");
    expect(screen.getByRole("alert")).toHaveTextContent("20.0×");
    for (const t of ["Requests", "Failed requests", "Latency p99"]) {
      expect(screen.getByRole("img", { name: new RegExp(t) })).toBeInTheDocument();
    }
    // The empty minute is a gap in the line, not a zero.
    const path = document.querySelectorAll("path.series").item(2).getAttribute("d") ?? "";
    expect(path.match(/M/g)?.length).toBe(2);
    expect(screen.getAllByRole("row")).toHaveLength(4); // header + 3 points
    // The lone points either side of the gap are drawn as dots.
    expect(document.querySelectorAll("figure.chart").item(2).querySelectorAll("circle.marker")).toHaveLength(2);
  });

  it("switches the time range and explains an empty app", async () => {
    const calls = routeFetch({
      "GET /api/v1/apps/shop/metrics?window=1h": () => report(),
      "GET /api/v1/apps/shop/metrics?window=6h": () => ({ ...report(), points: [], totals: point("2026-12-21T17:00:00Z", 0, 0) }),
    });
    render(<Metrics app="shop" />);
    await screen.findByText("Missed");
    await userEvent.click(screen.getByRole("button", { name: "Last 6h" }));
    expect(await screen.findByText(/No requests in the last 6h/)).toBeInTheDocument();
    expect(calls.map((c) => c.key)).toContain("GET /api/v1/apps/shop/metrics?window=6h");
  });

  it("rounds the top of the scale", () => {
    expect([0, 0.004, 0.005, 7, 12, 480].map(niceMax)).toEqual([1, 0.005, 0.005, 10, 20, 500]);
  });
});
