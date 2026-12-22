import { expect, test } from "@playwright/test";
import { TestApiClient } from "./fixtures";

test("installs and refreshes a package from one configured hub URL", async ({ page }) => {
  // Configure the backend with this origin's /catalog and /api URLs.
  // The fixture's example package serves review-helper and planning-helper.
  const hubOrigin = process.env.MULTICA_E2E_SKILL_HUB_ORIGIN;
  test.skip(!hubOrigin, "Requires the configured HTTPS package fixture");
  const source = `${hubOrigin}/packages/example`;
  const api = new TestApiClient();
  const id = crypto.randomUUID();
  await api.login(`skill-package-${id}@multica.ai`, "Skill Package Tester");
  const workspace = await api.ensureWorkspace("Skill Package", `skill-package-${id}`);

  try {
    await api.markUserOnboarded();
    await page.addInitScript((token) => {
      if (token) localStorage.setItem("multica_token", token);
      localStorage.setItem("multica:chat:isOpen", "false");
    }, api.getToken());

    await page.goto(`/${workspace.slug}/skills`, { waitUntil: "domcontentloaded" });
    await page.getByRole("button", { name: "New skill", exact: true }).filter({ hasText: "New skill" }).click();
    await page.getByRole("menuitem", { name: /^Import from URL/ }).click();
    const importDialog = page.getByRole("dialog", { name: "Import from URL" });
    await expect(importDialog.getByRole("link", { name: "Open Harness Hub" })).toHaveAttribute(
      "href", `${hubOrigin}/catalog`,
    );
    await importDialog.getByRole("textbox", { name: "Skill or package URL" }).fill(source);
    const importResult = page.waitForResponse((response) =>
      response.request().method() === "POST" &&
      new URL(response.url()).pathname === "/api/skills/import/harness-hub",
    );
    await importDialog.getByRole("button", { name: "Import", exact: true }).click();

    const imported = await importResult;
    const importedBody = await imported.json();
    expect(imported.status(), JSON.stringify(importedBody)).toBe(201);
    expect(importedBody).toMatchObject({
      package_name: "Example package",
      skills: [{ name: "review-helper" }, { name: "planning-helper" }],
    });
    await expect(importDialog.getByText("Installed package “Example package”")).toBeVisible();
    await expect(importDialog.getByText("review-helper", { exact: true })).toBeVisible();
    await expect(importDialog.getByText("planning-helper", { exact: true })).toBeVisible();
    await importDialog.getByRole("button", { name: "Close", exact: true }).last().click();

    const skillId = importedBody.skills[0].id;
    await page.goto(`/${workspace.slug}/skills/${skillId}`, { waitUntil: "domcontentloaded" });
    await page.getByRole("button", { name: "More actions", exact: true }).click();
    await page.getByRole("menuitem", { name: "Update from source" }).click();
    const updateDialog = page.getByRole("dialog", { name: "Update from source?" });
    await expect(updateDialog).toContainText("This updates all skills in “Example package”");
    const refreshResult = page.waitForResponse((response) =>
      response.request().method() === "POST" &&
      new URL(response.url()).pathname === `/api/skills/${skillId}/refresh`,
    );
    await updateDialog.getByRole("button", { name: "Update", exact: true }).click();
    const refreshed = await refreshResult;
    const refreshedBody = await refreshed.json();
    expect(refreshed.status(), JSON.stringify(refreshedBody)).toBe(200);
    expect(refreshedBody).toMatchObject({
      id: skillId,
      config: { origin: { type: "skill_hub", package_id: "example", source_url: source } },
    });
    await expect(updateDialog).toBeHidden();
  } finally {
    await api.deleteWorkspace();
  }
});
