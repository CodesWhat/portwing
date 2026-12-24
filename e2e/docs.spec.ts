// SPDX-License-Identifier: MIT

import { readFileSync } from "node:fs";
import path from "node:path";
import { expect, type Page } from "@playwright/test";
import { MOBILE, overflowsHorizontally, test } from "./fixtures";

test.describe("docs at 375px", () => {
  test.use({ viewport: MOBILE });

  test("mobile drawer opens, closes on Escape and returns focus to its trigger", async ({
    page,
  }) => {
    await page.goto("/docs");
    const trigger = page.locator("#nd-subnav").getByRole("button", { name: "Open Sidebar" });
    const drawer = page.locator("#nd-sidebar-mobile");

    await trigger.click();
    await expect(drawer).toBeVisible();
    await expect(drawer.getByRole("button", { name: "Close Sidebar" })).toBeFocused();

    await page.keyboard.press("Escape");
    await expect(drawer).toBeHidden();
    await expect(trigger).toBeFocused();
  });

  test("mobile drawer carries the theme toggle and the header has none", async ({ page }) => {
    await page.goto("/docs");
    await expect(page.locator("#top button.modetog")).toHaveCount(0);
    await expect(page.locator("#top")).not.toContainText("Compare");
    await page.locator("#top details.menu summary").click();
    await expect(
      page.locator("#top details.menu").getByRole("link", { name: "Compare" }),
    ).toHaveCount(0);

    await page.keyboard.press("Escape");

    await page.locator("#nd-subnav").getByRole("button", { name: "Open Sidebar" }).click();
    const toggle = page.locator("#nd-sidebar-mobile button.modetog");
    const html = page.locator("html");
    await expect(toggle).toBeVisible();
    const before = await html.getAttribute("data-mode");
    await toggle.click();
    await expect(html).not.toHaveAttribute("data-mode", before ?? "");
  });

  test("api-reference has no horizontal overflow", async ({ page }) => {
    const response = await page.goto("/docs/api-reference");
    expect(response?.status()).toBe(200);
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
    expect(await overflowsHorizontally(page)).toBe(false);
  });
});

test.describe("docs on desktop", () => {
  test.use({ colorScheme: "dark" });

  test("theme toggle lives in the sidebar, updates data-mode and aria-pressed and stores the choice", async ({
    page,
  }) => {
    await page.goto("/docs");
    const html = page.locator("html");
    const toggle = page.locator("#nd-sidebar button.modetog");
    await expect(page.locator("#top button.modetog")).toHaveCount(0);
    await expect(page.locator("#top")).not.toContainText("Compare");

    await expect(html).toHaveAttribute("data-mode", "dark");
    await expect(toggle).toHaveAttribute("aria-pressed", "true");

    await toggle.click();
    await expect(html).toHaveAttribute("data-mode", "light");
    await expect(toggle).toHaveAttribute("aria-pressed", "false");
    expect(await page.evaluate(() => localStorage.getItem("theme"))).toBe("light");
  });

  test("the TOC rail shows at 1440 and the layout has no horizontal overflow", async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto("/docs/api-reference");
    await expect(page.locator("#nd-toc")).toBeVisible();
    expect(await overflowsHorizontally(page)).toBe(false);
  });
});

test("the current docs explain the Compose setup", async ({ page }) => {
  await page.goto("/docs");
  await expect(
    page.getByText(/initial Compose setup gives Portwing a mounted Docker secret/),
  ).toBeVisible();
  await expect(page.getByText(/Sockguard mounts the raw Docker socket/)).toBeVisible();
  await expect(page.getByText(/Portwing connects\s+to the filtered socket/)).toBeVisible();
  await expect(page.getByText(/upgrade to Ed25519 key authentication/)).toBeVisible();
});

test("the native installation guide renders the verification instructions", async ({ page }) => {
  const response = await page.goto("/docs/installation");
  expect(response?.status()).toBe(200);
  await expect(
    page.getByRole("heading", { name: "Native installation", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("heading", { name: "Verify before installing" })).toBeVisible();
});

test("current docs keep their canonical URL and sidebar links", async ({ page }) => {
  const response = await page.goto("/docs/getting-started");
  expect(response?.status()).toBe(200);
  await expect(page).toHaveTitle(/Getting started/);
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute(
    "href",
    /\/docs\/getting-started$/,
  );
  await expect(page.locator('meta[name="description"]')).toHaveAttribute(
    "content",
    /Deploy Portwing/,
  );
  await expect(page.locator('#nd-sidebar a[href="/docs/configuration"]')).toBeVisible();
});

test("archived docs keep their versioned sidebar and canonical metadata", async ({ page }) => {
  const response = await page.goto("/docs/v1.8/getting-started");
  expect(response?.status()).toBe(200);
  await expect(page).toHaveTitle(/Getting Started \(v1\.8\)/);
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute(
    "href",
    /\/docs\/getting-started$/,
  );
  await expect(page.locator('meta[name="description"]')).toHaveAttribute(
    "content",
    /Deploy Portwing/,
  );
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute("content", /noindex.*follow/);
  await expect(page.locator('#nd-sidebar a[href="/docs/v1.8/configuration"]')).toBeVisible();
});

const currentVersion = JSON.parse(
  readFileSync(path.join(__dirname, "../docs/content/docs/current/meta.json"), "utf8"),
).title;
const archives = JSON.parse(
  readFileSync(path.join(__dirname, "../docs/content/docs/meta.json"), "utf8"),
).pages.filter((version: string) => /^v\d+\.\d+$/u.test(version));

const switcher = (page: Page) =>
  page.locator('button[aria-haspopup="dialog"]').filter({ hasText: currentVersion });

test("version switcher and page badge label the current docs line", async ({ page }) => {
  await page.goto("/docs/api-reference");
  await expect(switcher(page)).toBeVisible();
  await expect(page.locator("span.chip.nocase").filter({ hasText: currentVersion })).toBeVisible();
});

for (const version of archives) {
  test(`version switcher reaches the archived ${version} docs`, async ({ page }) => {
    await page.goto("/docs/api-reference");
    await switcher(page).click();
    await page.locator(`a[href="/docs/${version}"]`).click();
    await expect(page).toHaveURL(new URL(`/docs/${version}`, page.url()).href);
    await expect(page.getByText(`Archived documentation for ${version}`).first()).toBeVisible();
  });
}
