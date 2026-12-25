// SPDX-License-Identifier: MIT

import { expect } from "@playwright/test";
import { MOBILE, overflowsHorizontally, test } from "./fixtures";

test.describe("compare at 375px", () => {
  test.use({ viewport: MOBILE });

  for (const route of ["/compare", "/compare/portainer"]) {
    test(`${route} has no horizontal overflow`, async ({ page }) => {
      const response = await page.goto(route);
      expect(response?.status()).toBe(200);
      await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
      expect(await overflowsHorizontally(page)).toBe(false);
    });
  }
});

test("both products in a comparison fit on a phone", async ({ page }) => {
  await page.setViewportSize(MOBILE);
  await page.goto("/compare/komodo");
  const table = page.getByRole("table");
  await expect(table.getByRole("columnheader", { name: "Portwing" })).toBeVisible();
  // All three headers stay in the accessibility tree, or each value is read under the wrong product.
  await expect(table.getByRole("columnheader")).toHaveText(["Feature", "Komodo", "Portwing"]);
  const hidden = await table.evaluate((element) => {
    const box = element.parentElement as HTMLElement;
    return box.scrollWidth - box.clientWidth;
  });
  expect(hidden).toBe(0);
});

for (const slug of ["portainer", "komodo", "arcane", "hawser", "watchtower", "diun"]) {
  test(`/compare/${slug} leaves ties unmarked and explains every mark`, async ({ page }) => {
    await page.goto(`/compare/${slug}`);
    const table = page.getByRole("table");
    const ties = table.locator(".v.tie");
    expect(await ties.count()).toBeGreaterThan(0);
    await expect(ties.locator("svg")).toHaveCount(0);

    const legend = page.getByRole("group", { name: "Legend" });
    await expect(legend).toContainText("No mark: about even");
    const marks = (scope: typeof table) =>
      scope
        .locator("use")
        .evaluateAll((uses) => [...new Set(uses.map((use) => use.getAttribute("href")))].sort());
    expect(await marks(legend)).toEqual(await marks(table));
  });
}

test("a missing path serves the 404 page with a 404 status", async ({ page, problems }) => {
  const response = await page.goto("/no-such-page");
  // The browser logs the 404 document itself as a console error; that is the point here.
  const expected = (problem: string) => /status of 404.*\/no-such-page/.test(problem);
  problems.splice(0, problems.length, ...problems.filter((problem) => !expected(problem)));
  expect(response?.status()).toBe(404);
  expect(response?.headers()["content-security-policy"]).toContain("default-src 'self'");
  await expect(page.getByRole("link", { name: /home/i }).first()).toBeVisible();
});
