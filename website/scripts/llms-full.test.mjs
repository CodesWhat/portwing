// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test, { after } from "node:test";

import {
  buildLlmsFull,
  convertBody,
  DOCS_DIR,
  LLMS_TXT,
  maskCode,
  orderedSlugs,
  pageUrlFor,
  parsePage,
} from "./llms-full.mjs";

const made = [];
after(() => {
  for (const root of made) fs.rmSync(root, { recursive: true, force: true });
});

function docs(pages, files) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "llms-full-test-"));
  made.push(root);
  fs.writeFileSync(path.join(root, "meta.json"), JSON.stringify({ pages }));
  for (const [name, body] of Object.entries(files)) fs.writeFileSync(path.join(root, name), body);
  return root;
}

const mdx = (title, body) => `---\ntitle: ${title}\ndescription: About ${title}.\n---\n\n${body}\n`;
const URL = "https://portwing.codeswhat.com/docs/page";

test("an mdx file that meta.json does not list fails", () => {
  const root = docs(["index"], { "index.mdx": "", "new-page.mdx": "" });
  assert.throws(() => orderedSlugs(root), /not listed in meta\.json: new-page/);
});

test("a listed page with no file fails", () => {
  const root = docs(["index", "gone"], { "index.mdx": "" });
  assert.throws(() => orderedSlugs(root), /no file: gone/);
});

test("pages follow meta.json order and the output is stable", () => {
  const root = docs(["zed", "index"], {
    "index.mdx": mdx("Intro", "one"),
    "zed.mdx": mdx("Zed", "two"),
  });
  const llmsTxt = path.join(root, "llms.txt");
  fs.writeFileSync(llmsTxt, "# Portwing\n\n> Summary line.\n");
  const output = buildLlmsFull({ docsDir: root, llmsTxt });
  assert.equal(output, buildLlmsFull({ docsDir: root, llmsTxt }));
  assert.equal(
    output,
    "# Portwing\n\n> Summary line.\n\n" +
      "This is the full text of the current Portwing docs. Page index: https://portwing.codeswhat.com/llms.txt\n\n" +
      "---\n\n# Zed\n\nSource: https://portwing.codeswhat.com/docs/zed\n\n> About Zed.\n\ntwo\n\n" +
      "---\n\n# Intro\n\nSource: https://portwing.codeswhat.com/docs\n\n> About Intro.\n\none\n",
  );
});

test("Callouts become notes and warnings", () => {
  assert.equal(
    convertBody('<Callout type="info">\nRead this.\n</Callout>', URL),
    "**Note:** Read this.",
  );
  assert.equal(
    convertBody('<Callout type="warn" title="Careful">\nHot.\n</Callout>', URL),
    "**Warning: Careful**\n\nHot.",
  );
  assert.equal(
    convertBody('<Callout type="warn">\n```sh\nls\n```\n</Callout>', URL),
    "**Warning:**\n\n```sh\nls\n```",
  );
  assert.throws(
    () => convertBody('<Callout type="error">\nx\n</Callout>', URL),
    /unknown Callout type/,
  );
});

test("fenced and inline code are left byte for byte", () => {
  const source = [
    'Use `<Name>` and `<id>`, or `<Callout type="info">x</Callout>` and `[a](/b)`.',
    "A span can wrap `{<Tag>",
    "}` across lines.",
    "",
    "1. Step:",
    "",
    '   ```tsx title="a.tsx"',
    '   import x from "y";',
    "",
    "",
    '   <Callout type="warn">[in](/code) {/* kept */}</Callout>',
    "   ```",
    "",
    "````md",
    "```",
    "<Inner />",
    "```",
    "````",
  ].join("\n");
  assert.equal(convertBody(source, URL), source);
});

test("imports, exports, comments and heading anchors are dropped", () => {
  assert.equal(
    convertBody(
      'import { Callout } from "x";\n\nexport const a = 1;\n\n## Step [#step]\n\n{/* hidden */}\n\nRead the\nexport on its listener.',
      URL,
    ),
    "## Step\n\nRead the\nexport on its listener.",
  );
});

test("links become absolute in prose", () => {
  assert.equal(
    convertBody(
      "[a](/drydock-integration#event-replay) [b](/) [c](#here) [d](https://example.com/x)\n\n[e]: /configuration",
      URL,
    ),
    "[a](https://portwing.codeswhat.com/docs/drydock-integration#event-replay) " +
      `[b](https://portwing.codeswhat.com/docs) [c](${URL}#here) [d](https://example.com/x)\n\n` +
      "[e]: https://portwing.codeswhat.com/docs/configuration",
  );
});

test("relative links fail, outside code", () => {
  for (const link of ["[a](./x)", "[a](x#y)", "[a](../x)", "[a]: x"]) {
    assert.throws(() => convertBody(link, URL), /relative link/, link);
  }
  for (const text of ["[a](https://a.example/x)", "[a](mailto:a@b.example)", "`[a](./x)`"]) {
    assert.equal(convertBody(text, URL), text);
  }
});

test("frontmatter that spans lines fails", () => {
  assert.throws(
    () => parsePage("---\ntitle: T\ndescription: >-\n  Text.\n---\n\nbody\n"),
    /description must be on one line/,
  );
});

test("an .md page fails instead of being left out", () => {
  const root = docs(["index"], { "index.mdx": "", "extra.md": "" });
  assert.throws(() => orderedSlugs(root), /not listed in meta\.json: extra\.md/);
});

test("any other component or HTML outside code fails", () => {
  for (const source of ["<Tabs>\nx\n</Tabs>", "a <br/> b", '<Callout icon={x}>\ny\n</Callout>']) {
    assert.throws(() => convertBody(source, URL), /unhandled JSX or HTML/);
  }
});

test("every current page appears exactly once with its title and URL", () => {
  const lines = maskCode(buildLlmsFull()).text.split("\n");
  const files = fs.readdirSync(DOCS_DIR).filter((name) => name.endsWith(".mdx"));
  assert.ok(files.length > 0);
  for (const name of files) {
    const slug = name.slice(0, -".mdx".length);
    const { title } = parsePage(fs.readFileSync(path.join(DOCS_DIR, name), "utf8"));
    assert.equal(lines.filter((line) => line === `# ${title}`).length, 1, title);
    assert.equal(lines.filter((line) => line === `Source: ${pageUrlFor(slug)}`).length, 1, slug);
  }
});

test("llms.txt lists every docs page, every compare page and the full text", () => {
  const listed = new Set(
    [...fs.readFileSync(LLMS_TXT, "utf8").matchAll(/^- [^:\n]+: (\S+)$/gmu)].map((m) => m[1]),
  );
  // The compare routes are generated from the keys of this object.
  const routes = fs.readFileSync(
    new globalThis.URL("../src/lib/comparison-route-data.tsx", import.meta.url),
    "utf8",
  );
  const object = /const comparisonRouteDataBySlug = \{\n([\s\S]*?)\n\}/u.exec(routes)?.[1];
  const competitors = [...(object ?? "").matchAll(/^\s*"?([\w-]+)"?:/gmu)].map((m) => m[1]);
  assert.ok(competitors.length > 0);
  const expected = [
    ...orderedSlugs(DOCS_DIR).map(pageUrlFor),
    "https://portwing.codeswhat.com/compare",
    ...competitors.map((slug) => `https://portwing.codeswhat.com/compare/${slug}`),
    "https://portwing.codeswhat.com/llms-full.txt",
  ];
  assert.deepEqual(
    expected.filter((url) => !listed.has(url)),
    [],
  );
});
