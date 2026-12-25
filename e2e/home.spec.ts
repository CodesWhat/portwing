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

  test("Cmd/Ctrl+K focuses the feature search", async ({ page }) => {
    await page.goto("/");
    const search = page.getByRole("searchbox", { name: "Search capabilities" });
    await expect(search).toBeVisible();
    await expect(search).not.toBeFocused();

    // The page is server-rendered, so the search box is visible before React hydrates and
    // attaches the keydown listener. A press before then does nothing, so keep pressing until
    // the handler is live.
    await expect(async () => {
      await page.keyboard.press("ControlOrMeta+k");
      await expect(search).toBeFocused({ timeout: 500 });
    }).toPass();

    await search.fill("zzzz-no-such-capability");
    await expect(page.locator("#pempty")).toBeVisible();
  });

  test("capability descriptions render code spans and search matches their text", async ({
    page,
  }) => {
    await page.goto("/");
    const list = page.getByRole("list", { name: "Capabilities" });
    await expect(list.locator("code").filter({ hasText: /^sockguard\.yaml$/ })).toBeVisible();
    await expect(list).not.toContainText("`");

    // Retried because typing before React hydrates does not filter.
    const search = page.getByRole("searchbox", { name: "Search capabilities" });
    await expect(async () => {
      await search.fill("");
      await search.fill("in sockguard.yaml");
      await expect(page.locator("#pcount")).toHaveText(/^1 of /, { timeout: 500 });
    }).toPass();
    // Filtered-out rows must leave the screen, not only the count.
    await expect(list.locator("li.it:visible")).toHaveCount(1);
  });

  test("Escape clears the search and Clear search returns focus to it", async ({ page }) => {
    await page.goto("/");
    const search = page.getByRole("searchbox", { name: "Search capabilities" });
    const clear = page.getByRole("button", { name: "Clear search" });
    const empty = async () => {
      await expect(async () => {
        await search.fill("");
        await search.fill("zzzz-no-such-capability");
        await expect(clear).toBeVisible({ timeout: 500 });
      }).toPass();
      await expect(page.locator("#plist li:visible")).toHaveCount(0);
    };

    await empty();
    await search.press("Escape");
    await expect(search).toHaveValue("");
    await expect(search).not.toBeFocused();
    await expect(clear).toHaveCount(0);

    await empty();
    await clear.click();
    await expect(search).toHaveValue("");
    await expect(search).toBeFocused();
    await expect(clear).toHaveCount(0);
  });

  test("the capability list scrolls from the keyboard", async ({ page }) => {
    await page.goto("/");
    const list = page.getByRole("list", { name: "Capabilities" });
    await list.focus();
    await expect(list).toBeFocused();
    // Held briefly: WebKit animates key scrolling and an instant release moves nothing.
    await page.keyboard.press("ArrowDown", { delay: 150 });
    await expect.poll(() => list.evaluate((element) => element.scrollTop)).toBeGreaterThan(0);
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
