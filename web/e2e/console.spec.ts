import { expect, test, type Browser, type Page } from "@playwright/test";

// signIn opens url in a fresh browser profile and signs in with dev login.
async function signIn(browser: Browser, email: string, url = "http://console.localhost:8080/"): Promise<Page> {
  const page = await (await browser.newContext()).newPage();
  await page.goto(url);
  await page.getByPlaceholder("you@example.com").fill(email);
  await page.getByRole("button", { name: "Sign in" }).click();
  return page;
}

test("an owner shares an app, sets a secret, and sees it all audited", async ({ browser }) => {
  const kay = await signIn(browser, "kay@example.com");
  await expect(kay.getByRole("heading", { name: "Your apps" })).toBeVisible();
  await expect(kay.getByText("kay@example.com")).toBeVisible();
  await kay.getByRole("link", { name: "site", exact: true }).click();
  await expect(kay.getByRole("heading", { name: "site" })).toBeVisible();
  await expect(kay.getByText("running")).toBeVisible();
  await expect(kay.getByRole("cell", { name: "e2e-node" })).toBeVisible(); // which machine runs the copy

  // Share with Sam as a viewer.
  await kay.getByRole("link", { name: "Sharing" }).click();
  await kay.getByPlaceholder("sam@company.com").fill("sam@example.com");
  await kay.getByRole("button", { name: "Share" }).click();
  await expect(kay.getByRole("cell", { name: "sam@example.com" })).toBeVisible();

  // Set a secret: listed by name, value never shown.
  await kay.getByRole("link", { name: "Secrets" }).click();
  await kay.getByPlaceholder("API_KEY").fill("API_KEY");
  await kay.getByLabel("Value").fill("sk-e2e-secret-value");
  await kay.getByRole("button", { name: "Save" }).click();
  await expect(kay.getByRole("cell", { name: "API_KEY" })).toBeVisible();
  await expect(kay.locator("body")).not.toContainText("sk-e2e-secret-value");

  // Live logs over server-sent events.
  await kay.getByRole("link", { name: "Logs" }).click();
  await expect(kay.getByText("live")).toBeVisible();
  await expect(kay.getByLabel("App output")).toContainText("starting release");

  // The audit trail has all of it, with secret names only.
  await kay.getByRole("link", { name: "Audit" }).click();
  await expect(kay.getByText("access.granted")).toBeVisible();
  await expect(kay.getByText("secrets.set")).toBeVisible();
  await expect(kay.locator("body")).not.toContainText("sk-e2e-secret-value");
});

test("a viewer sees the app but not its controls; a stranger sees nothing", async ({ browser }) => {
  const sam = await signIn(browser, "sam@example.com");
  await sam.getByRole("link", { name: "site", exact: true }).click();
  await sam.getByRole("link", { name: "Sharing" }).click();
  await expect(sam.getByText("Only the app's owners and editors")).toBeVisible();
  const app = await signIn(browser, "sam@example.com", "http://site.localhost:8080/");
  await expect(app.getByRole("heading", { name: "Hello from the e2e site" })).toBeVisible();

  const eve = await signIn(browser, "eve@example.com");
  await expect(eve.getByText("No apps yet.")).toBeVisible();
  const denied = await signIn(browser, "eve@example.com", "http://site.localhost:8080/");
  await expect(denied.getByText("has not been shared with you")).toBeVisible();
});

test("the console sends a strict Content-Security-Policy and breaks none of it", async ({ browser }) => {
  const page = await signIn(browser, "kay@example.com");
  const violations: string[] = [];
  page.on("console", (m) => {
    if (/Content Security Policy|Refused to/i.test(m.text())) violations.push(m.text());
  });
  const resp = await page.goto("http://console.localhost:8080/");
  await page.getByRole("link", { name: "site", exact: true }).click();
  for (const tab of ["Logs", "Sharing", "Secrets", "Audit"]) {
    await page.getByRole("link", { name: tab }).click();
  }
  await page.waitForTimeout(500);
  expect(violations).toEqual([]);
  const csp = resp?.headers()["content-security-policy"] ?? "";
  expect(csp).toContain("script-src 'self'");
  expect(csp).toContain("frame-ancestors 'none'");
});
