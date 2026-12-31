// SPDX-License-Identifier: MIT

import { gunzipSync } from "node:zlib";
import { expect, type Page } from "@playwright/test";
import { STARTUP_ART } from "../website/src/components/startup-art";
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

  test("install commands scroll with the keyboard", async ({ page }) => {
    await page.goto("/");
    for (const id of ["quick", "secure", "native"]) {
      await page.locator(`#tab-${id}`).click();
      const code = page.locator(`#panel-${id} pre`);
      await expect(code).toHaveAttribute("tabindex", "0");
      if (id === "quick") {
        expect(await code.innerText()).toMatch(/^docker run -d /m);
      }
      await code.focus();
      await expect(code).toBeFocused();
      await page.keyboard.press("ArrowRight", { delay: 150 });
      await expect.poll(() => code.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0);
    }
  });

  test("roadmap controls name both states", async ({ page }) => {
    await page.goto("/");
    const older = page.locator("#roadmap .older > summary");
    await expect(older).toHaveAccessibleName(/^Show \d+ earlier releases$/);
    await older.press("Enter");
    await expect(older).toHaveAccessibleName("Hide earlier releases");
    const more = page.locator("#roadmap .row summary").first();
    await expect(more).toHaveAccessibleName(/^\+\d+ more$/);
    await more.press("Enter");
    await expect(more).toHaveAccessibleName("show less");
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

  test("the start scene paints the logo with the banner's colors", async ({ page }) => {
    await page.goto("/");
    const term = page.locator("#term");
    await term.scrollIntoViewIfNeeded();
    await term.getByRole("button", { name: "agent" }).click();
    await expect(term).toHaveAttribute("data-state", "done", { timeout: 30_000 });

    const rows = term.locator("#term-body .tl.logo");
    await expect(rows).toHaveCount(STARTUP_ART.length);
    // The first cell is a lower half block: clear on top, its color on the bottom.
    const bottom = STARTUP_ART[0].colors.slice(1, 7);
    const rgb = [0, 2, 4].map((at) => Number.parseInt(bottom.slice(at, at + 2), 16)).join(", ");
    const cell = rows.first().locator(".art-cell").first();
    await expect(cell).toHaveText("▄");
    await expect(cell).toHaveCSS(
      "background-image",
      new RegExp(`rgba\\(0, 0, 0, 0\\) 50%, rgb\\(${rgb}\\) 50%`),
    );
  });

  test("skip animation leaves the full terminal output in focus", async ({ page }) => {
    await page.goto("/");
    const term = page.locator("#term");
    await term.scrollIntoViewIfNeeded();
    const skip = term.getByRole("button", { name: "Skip animation" });
    await skip.press("Enter");
    await expect(term).toHaveAttribute("data-state", "done");
    await expect(term.locator("#term-body")).toBeFocused();
    await expect(term.locator("#term-body")).toContainText("compose sandbox active");
    await expect(skip).toBeHidden();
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
    await expect(term.locator("#term-live")).toHaveText("Playing change the path");
    await expect(term).toHaveAttribute("data-state", "done", { timeout: 30_000 });
    expect(await term.locator("#term-body .tl").count()).toBeGreaterThan(1);
    await expect(term.locator(".caret")).toHaveCount(0);
    await expect(term.locator("#term-live")).toHaveText(
      "Finished playing change the path. 401 Unauthorized",
    );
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
    await term.getByRole("button", { name: "bad path" }).click();
    await expect(term.locator("#term-live")).toHaveText(
      "Finished playing change the path. 401 Unauthorized",
    );
    await expect(term.locator(".caret")).toHaveCount(0);
  });
});

test.describe("install analytics", () => {
  // Analytics only runs on the production hostname with a project key. Both are faked here: the
  // hostname is served from the local export, the key is written into the bundle, and every
  // request to the PostHog proxy is answered by the test, so nothing reaches the real one.
  const SITE = "https://portwing.codeswhat.com";
  const PROXY = "https://e.codeswhat.com";
  const BUILD_ENV = {
    NEXT_PUBLIC_POSTHOG_PROJECT_TOKEN: "phc_e2e",
    NEXT_PUBLIC_POSTHOG_HOST: PROXY,
    NEXT_PUBLIC_POSTHOG_UI_HOST: "https://us.posthog.com",
  };
  type Sent = { event: string; properties: Record<string, unknown> };
  let sent: Sent[] = [];

  const ctas = () => sent.filter(({ event }) => event === "cta activated");
  const ctaIds = () => ctas().map(({ properties }) => properties.cta_id);

  // WebKit preconnects to the page's own origin outside request routing, which would open a
  // connection to the real site. Anything not on loopback goes to a dead proxy instead.
  test.use({ hasTouch: true, proxy: { server: "http://127.0.0.1:1", bypass: "127.0.0.1" } });

  // That preconnect then fails, and only that exact report is expected.
  test.afterEach(({ problems }) => {
    const expected = `console error: Failed to preconnect to ${SITE}/. Error: `;
    for (let i = problems.length - 1; i >= 0; i--) {
      if (problems[i].startsWith(expected)) problems.splice(i, 1);
    }
  });

  test.beforeEach(async ({ page, context, baseURL }) => {
    sent = [];
    await context.route(`${SITE}/**`, async (route) => {
      const { pathname, search } = new URL(route.request().url());
      const response = await route.fetch({ url: `${baseURL}${pathname}${search}` });
      if (!pathname.endsWith(".js")) return route.fulfill({ response });
      let body = await response.text();
      for (const [name, value] of Object.entries(BUILD_ENV)) {
        body = body.replace(new RegExp(`\\b[\\w$.]+\\.env\\.${name}\\b`, "g"), `"${value}"`);
      }
      return route.fulfill({ response, body });
    });
    await context.route(`${PROXY}/**`, async (route) => {
      const body = route.request().postDataBuffer();
      if (body) {
        const text = (body[0] === 0x1f && body[1] === 0x8b ? gunzipSync(body) : body).toString();
        const payload = JSON.parse(
          text.startsWith("data=")
            ? Buffer.from(decodeURIComponent(text.slice(5)), "base64").toString()
            : text,
        );
        sent.push(...[payload.batch ?? payload].flat());
      }
      await route.fulfill({
        status: 200,
        headers: {
          "access-control-allow-origin": SITE,
          "access-control-allow-credentials": "true",
        },
        contentType: "application/json",
        body: "{}",
      });
    });
    // A beacon sent while the page unloads can slip past request routing, so none is sent.
    await page.addInitScript(() => {
      Navigator.prototype.sendBeacon = () => true;
    });
    // posthog-js drops events from automated browsers.
    await page.addInitScript(() => {
      Object.defineProperty(Navigator.prototype, "webdriver", { get: () => false });
      // Headless Chromium also names itself in the client hint brands.
      Object.defineProperty(Navigator.prototype, "userAgentData", { get: () => undefined });
    });
    await page.goto(`${SITE}/`);
    // The pageview is sent from an effect, so the page is hydrated and PostHog is loaded.
    await expect.poll(() => sent.map(({ event }) => event)).toContain("$pageview");
  });

  const tabNamed = (page: Page, name: string) => page.getByRole("tab", { name });

  test("only a click or tap on another tab counts as a tab choice", async ({ page }) => {
    await tabNamed(page, "Quick").click();
    await tabNamed(page, "Secure").click();
    await tabNamed(page, "Secure").click();
    await tabNamed(page, "Native").tap();
    await tabNamed(page, "Native").tap();

    await expect.poll(ctaIds).toEqual(["install_tab", "install_tab"]);
    for (const { properties } of ctas()) expect(properties.placement).toBe("get_started");
  });

  test("arrow, Home and End move the selection without sending", async ({ page }) => {
    await tabNamed(page, "Quick").focus();
    for (const [key, name] of [
      ["ArrowRight", "Secure"],
      ["ArrowLeft", "Quick"],
      ["ArrowLeft", "Native"],
      ["Home", "Quick"],
      ["End", "Native"],
      // Enter and Space on the selected tab are not a new choice either.
      ["Enter", "Native"],
      ["Space", "Native"],
    ]) {
      await page.keyboard.press(key);
      await expect(tabNamed(page, name)).toBeFocused();
      await expect(tabNamed(page, name)).toHaveAttribute("aria-selected", "true");
    }

    // Events leave in order, so these two arriving alone means the keys above sent nothing.
    for (const [key, name] of [
      ["Enter", "Quick"],
      ["Space", "Secure"],
    ]) {
      await tabNamed(page, name).focus();
      await page.keyboard.press(key);
      await expect(tabNamed(page, name)).toHaveAttribute("aria-selected", "true");
    }
    await expect.poll(ctaIds).toEqual(["install_tab", "install_tab"]);
  });

  test("copying from a command block sends that tab's install CTA once", async ({ page }) => {
    // Records, per copy event, whether the page cancelled it and so took over the clipboard.
    await page.evaluate(() => {
      const copies: boolean[] = [];
      Object.assign(window, { copies });
      window.addEventListener("copy", (event) => copies.push(event.defaultPrevented));
    });
    const copy = async (selector: string) => {
      await page.locator(selector).evaluate((node) => {
        window.getSelection()?.selectAllChildren(node);
      });
      await page.keyboard.press("ControlOrMeta+c");
    };

    // Outside every command block, then an empty selection inside one.
    await copy("#gs-h");
    await copy("#panel-quick .note");
    await page.locator("#panel-quick pre code").evaluate((node) => {
      window.getSelection()?.collapse(node, 0);
      node.dispatchEvent(new ClipboardEvent("copy", { bubbles: true }));
    });

    await copy("#panel-quick pre code");
    await tabNamed(page, "Secure").click();
    await copy("#panel-secure pre code");
    await tabNamed(page, "Native").click();
    await copy("#panel-native pre code");

    await expect
      .poll(ctaIds)
      .toEqual(["install_quick", "install_tab", "install_secure", "install_tab", "install_native"]);
    expect(JSON.stringify(ctas())).not.toMatch(/docker|cosign|Install Portwing/);
    const copies = await page.evaluate(() => (window as unknown as { copies: boolean[] }).copies);
    // Two outside, one synthetic with nothing selected, one per tab.
    expect(copies).toHaveLength(6);
    expect(copies).not.toContain(true);
  });

  test("a copy counts only with command text in the selection", async ({ page }) => {
    // Selects from a point in one node to a point in another, then copies.
    const copy = async (panel: string, from: [string, number], to: [string, number]) => {
      await page.locator(`#panel-${panel} .code`).evaluate(
        (block, [[start, startOffset], [end, endOffset]]) => {
          const at = (selector: string) => block.querySelector(selector) as Node;
          window.getSelection()?.setBaseAndExtent(at(start), startOffset, at(end), endOffset);
        },
        [from, to],
      );
      await page.keyboard.press("ControlOrMeta+c");
    };

    // The label alone, the label up to the edge of the command, and a line break inside it.
    await copy("quick", [".lab", 0], [".lab", 2]);
    await copy("quick", [".lab", 0], ["pre", 0]);
    await page.locator("#panel-quick pre code").evaluate((code) => {
      const lineBreak = [...code.childNodes].find((node) => node.textContent === "\n");
      if (!lineBreak) throw new Error("no line break in the command");
      window.getSelection()?.selectAllChildren(code);
      window.getSelection()?.setBaseAndExtent(lineBreak, 0, lineBreak, 1);
    });
    await page.keyboard.press("ControlOrMeta+c");

    // Sent after the three above, so arriving first means they sent nothing.
    await tabNamed(page, "Secure").click();
    // The label plus some of the command, then some of the command alone.
    await copy("secure", [".lab", 0], ["pre code", 1]);
    await copy("secure", ["pre code", 0], ["pre code", 1]);

    await expect.poll(ctaIds).toEqual(["install_tab", "install_secure", "install_secure"]);
  });
});
