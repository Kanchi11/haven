import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { AppsPage } from "./AppsPage";
import { NodesPage } from "./NodesPage";
import { Overview } from "./tabs/Overview";
import type { AppInfo } from "../api";
import { ago } from "../components/ui";

function stubFetch(routes: Record<string, (body?: unknown) => [number, unknown]>) {
  const calls: { key: string; body?: unknown }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const key = `${init?.method ?? "GET"} ${url}`;
      const body = init?.body ? JSON.parse(init.body as string) : undefined;
      calls.push({ key, body });
      const h = routes[key];
      const [status, out] = h ? h(body) : [404, { error: "no route " + key }];
      return new Response(JSON.stringify(out), { status });
    }),
  );
  return calls;
}

afterEach(() => vi.unstubAllGlobals());

const app = (over: Partial<AppInfo>): AppInfo => ({ name: "a", url: "https://a.example.com", running: true, restarts: 0, current: "r1", ...over });

describe("AppsPage dashboard", () => {
  it("counts apps by state and points at the ones that need attention", async () => {
    stubFetch({
      "GET /api/v1/apps": () => [
        200,
        {
          apps: [
            app({ name: "shop" }),
            app({ name: "blog", asleep: true, running: false }),
            app({ name: "api", running: false, releases: [{ id: "r2", status: "failed", error: "pip install failed" }] }),
            app({ name: "big", unschedulable: "no machine has 4096 MB free" }),
          ],
        },
      ],
    });
    render(
      <MemoryRouter>
        <AppsPage />
      </MemoryRouter>,
    );
    const summary = await screen.findByLabelText("Summary");
    expect(within(summary).getByText("need attention").previousSibling).toHaveTextContent("2");
    expect(within(summary).getByText("asleep").previousSibling).toHaveTextContent("1");
    expect(screen.getByText("Last deploy failed: pip install failed")).toBeInTheDocument();
    expect(screen.getByText("Cannot place a copy: no machine has 4096 MB free")).toBeInTheDocument();
  });

  it("filters by name when there are many apps", async () => {
    const names = ["alpha", "beta", "gamma", "delta", "epsilon"];
    stubFetch({ "GET /api/v1/apps": () => [200, { apps: names.map((name) => app({ name })) }] });
    render(
      <MemoryRouter>
        <AppsPage />
      </MemoryRouter>,
    );
    await userEvent.type(await screen.findByPlaceholderText("Find an app…"), "ta");
    const cards = within(screen.getByRole("list", { name: "Apps" })).getAllByRole("listitem");
    expect(cards.map((c) => within(c).getAllByRole("link")[0]?.textContent)).toEqual(["beta", "delta"]);
  });
});

describe("NodesPage", () => {
  it("shows each machine's memory and flags one that stopped answering", async () => {
    const now = new Date().toISOString();
    stubFetch({
      "GET /api/v1/nodes": () => [
        200,
        {
          nodes: [
            { name: "node-1", addr: "10.0.0.5", alive: true, capacity_mb: 2048, used_mb: 1920, copies: 7, last_seen: now },
            { name: "node-2", addr: "10.0.0.6", alive: false, capacity_mb: 2048, used_mb: 0, copies: 0, last_seen: now },
          ],
        },
      ],
    });
    render(
      <MemoryRouter>
        <NodesPage />
      </MemoryRouter>,
    );
    expect(await screen.findByRole("meter", { name: "1920 of 2048 MB used" })).toBeInTheDocument();
    expect(screen.getByText("gone")).toBeInTheDocument();
    expect(screen.getByText("1 / 2")).toBeInTheDocument();
  });
});

describe("Overview controls", () => {
  it("scales an app and puts it to sleep", async () => {
    const calls = stubFetch({
      "POST /api/v1/apps/shop/scale": () => [200, app({ name: "shop", replicas: 3 })],
      "POST /api/v1/apps/shop/sleep": () => [200, app({ name: "shop", asleep: true })],
    });
    const changed = vi.fn();
    render(
      <MemoryRouter>
        <Overview info={app({ name: "shop", replicas: 1 })} onChange={changed} />
      </MemoryRouter>,
    );
    const copies = screen.getByLabelText("Copies");
    await userEvent.clear(copies);
    await userEvent.type(copies, "3");
    await userEvent.click(screen.getByRole("button", { name: "Apply" }));
    await screen.findByText("Copies set to 3.");
    await userEvent.click(screen.getByRole("button", { name: "Sleep now" }));
    await waitFor(() => expect(changed).toHaveBeenCalledTimes(2));
    expect(calls.map((c) => [c.key, c.body])).toEqual([
      ["POST /api/v1/apps/shop/scale", { replicas: 3 }],
      ["POST /api/v1/apps/shop/sleep", { after: "now" }],
    ]);
  });

  it("tells a viewer the controls are for owners and editors", async () => {
    stubFetch({ "POST /api/v1/apps/shop/wake": () => [403, { error: "forbidden" }] });
    render(
      <MemoryRouter>
        <Overview info={app({ name: "shop", asleep: true, running: false })} onChange={() => {}} />
      </MemoryRouter>,
    );
    await userEvent.click(screen.getByRole("button", { name: "Wake now" }));
    expect(await screen.findByText("Only the app's owners and editors can change these.")).toBeInTheDocument();
  });
});

describe("ago", () => {
  it("says how long ago in words", () => {
    const now = Date.parse("2026-12-23T12:00:00Z");
    expect(ago("2026-12-23T11:59:30Z", now)).toBe("30s ago");
    expect(ago("2026-12-23T11:00:00Z", now)).toBe("1 h ago");
    expect(ago("not a time", now)).toBe("not a time");
  });
});

describe("What's wrong", () => {
  it("shows Haven's diagnosis for a failing app, and nothing for a healthy one", async () => {
    stubFetch({
      "GET /api/v1/apps/bot/diagnosis": () => [
        200,
        { healthy: false, summary: "x", findings: [{ problem: "The app needs the setting OPENAI_API_KEY", evidence: "KeyError: 'OPENAI_API_KEY'", fix: "haven secrets set bot OPENAI_API_KEY=..." }] },
      ],
    });
    render(
      <MemoryRouter>
        <Overview info={app({ name: "bot", running: false, releases: [{ id: "r1", status: "failed" }] })} onChange={() => {}} />
      </MemoryRouter>,
    );
    expect(await screen.findByText("The app needs the setting OPENAI_API_KEY")).toBeInTheDocument();
    expect(screen.getByText("KeyError: 'OPENAI_API_KEY'")).toBeInTheDocument();

    const calls = stubFetch({});
    render(
      <MemoryRouter>
        <Overview info={app({ name: "fine", releases: [{ id: "r2", status: "live" }] })} onChange={() => {}} />
      </MemoryRouter>,
    );
    expect(calls.filter((c) => c.key.includes("diagnosis/fine"))).toHaveLength(0);
  });
});
