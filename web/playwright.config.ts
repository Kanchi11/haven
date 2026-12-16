import { defineConfig } from "@playwright/test";

// The tests run against a real Haven started by e2e/start-haven.sh.
// PW_CHANNEL=chrome uses an installed Google Chrome instead of Playwright's
// own browser download.
export default defineConfig({
  testDir: "e2e",
  timeout: 30_000,
  fullyParallel: false,
  workers: 1,
  reporter: process.env.CI ? [["github"], ["html", { open: "never" }]] : "list",
  use: {
    baseURL: "http://console.localhost:8080",
    channel: process.env.PW_CHANNEL || undefined,
    trace: "retain-on-failure",
  },
  webServer: {
    command: "./e2e/start-haven.sh",
    url: "http://127.0.0.1:8799/", // opened by the script once the test app is deployed
    timeout: 60_000,
    reuseExistingServer: false,
    stdout: "ignore",
    stderr: "pipe",
  },
});
