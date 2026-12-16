import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router";
import { AppsPage } from "./AppsPage";
import { Sharing } from "./tabs/Sharing";
import { Secrets } from "./tabs/Secrets";
import { Audit } from "./tabs/Audit";
import { Logs } from "./tabs/Logs";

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
