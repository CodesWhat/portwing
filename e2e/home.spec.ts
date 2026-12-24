// SPDX-License-Identifier: MIT

import { expect } from "@playwright/test";
import { MOBILE, overflowsHorizontally, test } from "./fixtures";

test.describe("home at 375px", () => {
  test.use({ viewport: MOBILE });

  test("mobile menu opens, closes on Escape and returns focus to the trigger", async ({ page }) => {
    await page.goto("/");
    const menu = page.locator("details.menu");
    const trigger = menu.locator("summary");

    await trigger.click();
    await expect(menu).toHaveJSProperty("open", true);
    await expect(menu.getByRole("link", { name: "Compare" })).toBeVisible();

    await page.keyboard.press("Escape");
    await expect(menu).toHaveJSProperty("open", false);
    await expect(trigger).toBeFocused();
  });

  test("has no horizontal overflow", async ({ page }) => {
    await page.goto("/");
    await page.waitForLoadState("load");
    expect(await overflowsHorizontally(page)).toBe(false);
  });
});

test.describe("home on desktop", () => {
  test.use({ colorScheme: "dark" });

  test("theme toggle updates data-mode and aria-pressed and persists", async ({ page }) => {
    await page.goto("/");
    const html = page.locator("html");
    const toggle = page.locator("button.modetog");

    await expect(html).toHaveAttribute("data-mode", "dark");
    await expect(toggle).toHaveAttribute("aria-pressed", "true");

    await toggle.click();
    await expect(html).toHaveAttribute("data-mode", "light");
    await expect(toggle).toHaveAttribute("aria-pressed", "false");

    // The choice is stored, so it wins over the system scheme after a reload.
    await page.reload();
    await expect(html).toHaveAttribute("data-mode", "light");
    await expect(toggle).toHaveAttribute("aria-pressed", "false");

    await toggle.click();
    await expect(html).toHaveAttribute("data-mode", "dark");
    await expect(toggle).toHaveAttribute("aria-pressed", "true");
  });

  test("the hero ends with a plain release line instead of badges and a chart", async ({
    page,
  }) => {
    await page.goto("/");
    const hero = page.locator("#hero");
    await expect(hero.locator(".relline")).toHaveText(
      /^v\d+\.\d+\.\d+ · MIT · amd64, arm64, arm\/v7$/,
    );
    await expect(hero.getByRole("link", { name: /^v\d/ })).toHaveAttribute("href", /\/releases$/);
    await expect(hero.locator("img")).toHaveCount(1);
  });

  test("badges and the star chart sit in the project block, Sponsor in the footer", async ({
    page,
  }) => {
    await page.goto("/");
    const project = page.getByRole("region", { name: "Project" });
    await expect(project.getByRole("list", { name: "Project badges" })).toBeAttached();
    await expect(project.locator(".starcard img").first()).toHaveAttribute("loading", "lazy");
    await expect(page.locator("#footer").getByRole("link", { name: "Sponsor" })).toHaveAttribute(
      "href",
      "https://github.com/sponsors/CodesWhat",
    );
  });

  test("sections run from the demo through install and capabilities to the FAQ", async ({
    page,
  }) => {
    await page.goto("/");
    const ids = await page
      .locator("main > section")
      .evaluateAll((sections) => sections.map((section) => section.id));
    expect(ids).toEqual([
      "hero",
      "demo",
      "get-started",
      "features",
      "roadmap",
      "compare",
      "ecosystem",
      "project",
      "faq",
    ]);
  });

  test("capability rows render code spans and link to existing docs sections", async ({
    page,
    request,
  }) => {
    await page.goto("/");
    const section = page.locator("#features");
    await expect(section.locator("code").filter({ hasText: /^sockguard\.yaml$/ })).toBeVisible();
    await expect(section).not.toContainText("`");

    const hrefs = await section
      .locator("h4 a")
      .evaluateAll((links) => links.map((link) => link.getAttribute("href") ?? ""));
    expect(hrefs).toHaveLength(14);
    for (const href of hrefs) {
      const [path, anchor] = href.split("#");
      const response = await request.get(path);
      expect(response.status(), href).toBe(200);
      if (anchor) expect(await response.text(), href).toContain(`id="${anchor}"`);
    }
  });

  test("terminal replay plays and reaches its done state", async ({ page }) => {
    await page.goto("/");
    const term = page.locator("#term");
    await term.scrollIntoViewIfNeeded();

    // Replaying a scene cancels the autoplay and runs just that one.
    const replay = term.getByRole("button", { name: "bad path" });
    await replay.click();
    await expect(replay).toHaveAttribute("aria-pressed", "true");
    await expect(term).toHaveAttribute("data-state", "playing");
    await expect(term).toHaveAttribute("data-state", "done", { timeout: 30_000 });
    expect(await term.locator("#term-body .tl").count()).toBeGreaterThan(1);
    await expect(term.locator(".caret")).toHaveCount(0);
  });
});

test("the Native tab links the package and bundle used by each verification command", async ({
  page,
}) => {
  await page.goto("/");
  const nativeTab = page.getByRole("tab", { name: "Native" });
  const panel = page.getByRole("tabpanel", { name: "Native" });
  await expect(async () => {
    await nativeTab.click();
    await expect(panel).toBeVisible({ timeout: 500 });
  }).toPass();

  const commands = panel.locator("pre code");
  const releaseRoot = "https://github.com/CodesWhat/portwing/releases/download";
  for (const format of ["deb", "rpm"]) {
    const link = panel.getByRole("link", { name: `.${format} package` });
    const bundle = panel.getByRole("link", {
      name: `.${format} signature bundle`,
    });
    await expect(link).toBeVisible();
    await expect(bundle).toBeVisible();

    const verifiedAsset = (await commands.textContent())?.match(
      new RegExp(
        `--bundle=(portwing_(\\d+\\.\\d+\\.\\d+)_linux_amd64\\.${format})\\.bundle \\1\\s`,
      ),
    );
    expect(verifiedAsset, `verification command for .${format}`).not.toBeNull();
    const [, filename, release] = verifiedAsset ?? [];
    await expect(link).toHaveAttribute("href", `${releaseRoot}/v${release}/${filename}`);
    await expect(bundle).toHaveAttribute("href", `${releaseRoot}/v${release}/${filename}.bundle`);

    for (const download of [link, bundle]) {
      expect(
        await download.evaluate((element) => {
          const code = element.closest('[role="tabpanel"]')?.querySelector("pre code");
          return Boolean(
            code && element.compareDocumentPosition(code) & Node.DOCUMENT_POSITION_FOLLOWING,
          );
        }),
      ).toBe(true);
    }
  }
});

test.describe("home with reduced motion", () => {
  test.use({ reducedMotion: "reduce" });

  test("terminal shows its final content without playing", async ({ page }) => {
    await page.goto("/");
    const term = page.locator("#term");
    await expect(term).toHaveAttribute("data-state", "done");
    expect(await term.locator("#term-body .tl").count()).toBeGreaterThan(1);
    await expect(term.locator(".caret")).toHaveCount(0);
  });
});
