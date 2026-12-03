import { expect, test } from "@playwright/test";
import { createDomain, fixturesURL, owner, signIn, sourceToken } from "./env";

test("SCN-CON-001 the wizard tests Confluence, lists spaces, sets a domain and saves owner-only", async ({
  page,
}) => {
  await signIn(page, owner);
  await createDomain(page, "Engineering");
  await page.goto("/settings/connections");
  await page.getByRole("link", { name: "Add a connection" }).first().click();

  await page.getByLabel("Source type").selectOption("confluence");
  await page.getByLabel("Name").fill("acme-public");
  await page.getByLabel("Base URL").fill(`${fixturesURL}/confluence`);
  await page.getByLabel("Personal access token").fill(sourceToken);
  await page.getByRole("button", { name: "Test the connection" }).click();
  await expect(page.getByText("Connected as Assay Reader.")).toBeVisible();
  await page.getByRole("button", { name: "Next" }).click();

  await expect(page.getByRole("checkbox", { name: "RST Acme Restricted" })).toBeVisible();
  await page.getByRole("checkbox", { name: "ENG Acme Engineering" }).check();
  await page.getByRole("button", { name: "Next" }).click();

  await page.getByLabel("Default domain").selectOption({ label: "Engineering" });
  await expect(page.getByText("Only you can read the content of the new connection.")).toBeVisible();
  await page.getByRole("button", { name: "Save the connection" }).click();

  await expect(page.getByRole("heading", { name: "acme-public", level: 2 })).toBeVisible();
  await expect(page.getByLabel("Default domain")).toHaveValue(/\d+/);
  await page.getByRole("link", { name: "All connections" }).click();
  const row = page.getByRole("row", { name: /acme-public/ });
  await expect(row).toContainText("Owner only");
});

test("SCN-SYN-003 sync now and reconcile now add two runs and update the permissions check", async ({
  page,
}) => {
  // The test waits for two real runs, each with a wait of up to 30 s, so
  // the default test timeout of 30 s is too short on a slow runner.
  test.setTimeout(120_000);
  await signIn(page, owner);
  await page.goto("/settings/connections");
  await page.getByRole("link", { name: "acme-public" }).click();
  const runs = page.getByTestId("run-row");
  const manual = runs.filter({ hasText: "Manual" });
  // The schedule can queue runs of its own. Wait until none is open.
  const idle = async () =>
    expect(runs.filter({ hasText: /Queued|Running/ })).toHaveCount(0, { timeout: 30_000 });
  const runID = async (row: typeof runs) =>
    Number((await row.getAttribute("data-run-id", { timeout: 1_000 }).catch(() => null)) ?? 0);
  // The list shows the newest runs first and only the last ones, so the
  // test follows run IDs, not the number of rows.
  await expect(runs.first().or(page.getByText("No run yet."))).toBeVisible();
  await idle();
  const before = (await runs.count()) > 0 ? await runID(runs.first()) : 0;

  await page.getByRole("button", { name: "Sync now" }).click();
  await expect(page.getByText("The run is in the queue.")).toBeVisible();
  const sync = manual.filter({ hasText: "Sync" }).first();
  await expect.poll(() => runID(sync), { timeout: 30_000 }).toBeGreaterThan(before);
  await idle();
  await expect(sync).toContainText("Succeeded");
  await expect(sync).toContainText(/\d+ new, \d+ changed/);
  const synced = await runID(sync);

  await page.getByRole("button", { name: "Reconcile now" }).click();
  await expect(page.getByText("The run is in the queue.")).toBeVisible();
  const reconcile = manual.filter({ hasText: "Reconciliation" }).first();
  await expect.poll(() => runID(reconcile), { timeout: 30_000 }).toBeGreaterThan(synced);
  await idle();
  await expect(reconcile).toContainText("Succeeded");
  await expect(reconcile).toContainText(/\d+ deleted/);
  await expect(page.getByTestId("permissions-checked")).toHaveText(/Permissions checked .*(now|second)/, {
    timeout: 10_000,
  });
});

test("SCN-VIS-003 adding a group needs the confirmation and writes an audit entry", async ({ page }) => {
  await signIn(page, owner);
  await page.goto("/settings/connections");
  await expect(page.getByRole("row", { name: /Registry/ })).toContainText("Everyone");
  await page.getByRole("link", { name: "acme-public" }).click();

  await page.getByRole("checkbox", { name: "Everyone" }).check();
  const confirm = page.getByRole("checkbox", {
    name: "All members of these groups can read this scope in the source system.",
  });
  await expect(confirm).toBeVisible();
  await page.getByRole("button", { name: "Save visibility" }).click();
  await expect(page.getByText("Confirm the sentence before you add a group.")).toBeVisible();

  await confirm.check();
  await page.getByRole("button", { name: "Save visibility" }).click();
  await expect(page.getByText("Visibility is saved.")).toBeVisible();
  await page.getByRole("link", { name: "All connections" }).click();
  await expect(page.getByRole("row", { name: /acme-public/ })).toContainText("Everyone");

  await page.goto("/settings/audit");
  await expect(page.getByRole("cell", { name: "connections.visibility" }).first()).toBeVisible();
});
