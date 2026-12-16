import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, describeSubject } from "./api";

function mockFetch(status: number, body: unknown) {
  const fn = vi.fn(async () => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }));
  vi.stubGlobal("fetch", fn);
  return fn;
}

afterEach(() => vi.unstubAllGlobals());

describe("api", () => {
  it("sends the CSRF header on changes, not on reads", async () => {
    const f = mockFetch(200, { grants: [] });
    await api.access("notes");
    await api.changeAccess("notes", [{ relation: "viewer", subject: "sam@x.com" }], []);
    const [getCall, postCall] = f.mock.calls as unknown as [[string, RequestInit], [string, RequestInit]];
    expect(getCall[0]).toBe("/api/v1/apps/notes/access");
    expect((getCall[1].headers as Record<string, string>)["X-Haven-CSRF"]).toBeUndefined();
    expect((postCall[1].headers as Record<string, string>)["X-Haven-CSRF"]).toBe("1");
    expect(JSON.parse(postCall[1].body as string)).toEqual({ grant: [{ relation: "viewer", subject: "sam@x.com" }], revoke: [] });
  });

  it("encodes app names in paths", async () => {
    const f = mockFetch(200, { name: "x" });
    await api.app("a/../b");
    expect((f.mock.calls[0] as unknown as [string])[0]).toBe("/api/v1/apps/a%2F..%2Fb");
  });

  it("turns API errors into ApiError with the server's message", async () => {
    mockFetch(403, { error: "you need share permission on notes; ask its owner" });
    const err = await api.changeAccess("notes", [], []).catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err.status).toBe(403);
    expect(err.message).toContain("share permission");
  });
});

describe("describeSubject", () => {
  it.each([
    ["user:*", "Anyone signed in"],
    ["user:sam@x.com", "sam@x.com"],
    ["domain:x.com", "Anyone @x.com"],
    ["group:eng#member", "Group eng"],
  ])("%s -> %s", (input, want) => expect(describeSubject(input)).toBe(want));
});
