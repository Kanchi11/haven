import { describe, expect, it } from "vitest";
import { safeHref } from "./ui";

describe("safeHref", () => {
  it("allows web links only", () => {
    expect(safeHref("http://notes.localhost:8080")).toBe("http://notes.localhost:8080");
    expect(safeHref("https://x.dev/a")).toBe("https://x.dev/a");
    for (const bad of ["javascript:alert(1)", "JaVaScRiPt:alert(1)", "data:text/html,<b>", "//evil.com", "", undefined]) {
      expect(safeHref(bad)).toBeUndefined();
    }
  });
});
