// SPDX-License-Identifier: MIT

// Writes out/llms-full.txt, the current docs as one plain Markdown file, for
// AI agents that cannot get past the bot check in front of the HTML pages. It runs
// after next build so that nothing generated sits in public/.
import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";

const SCRIPT_FILE = fileURLToPath(import.meta.url);
const PROJECT_DIR = path.resolve(path.dirname(SCRIPT_FILE), "..");
export const DOCS_DIR = path.resolve(PROJECT_DIR, "../docs/content/docs/current");
export const LLMS_TXT = path.join(PROJECT_DIR, "public/llms.txt");

const ORIGIN = "https://portwing.codeswhat.com";
const DOCS_URL = `${ORIGIN}/docs`;
const NOTE_LABELS = { info: "Note", warn: "Warning" };

// Private-use characters, so a placeholder cannot collide with anything typed.
const OPEN = "\uE000";
const CLOSE = "\uE001";

const FENCE = /^[ \t]*(?:>[ \t]*)*(?:(?:[-*+]|\d+[.)])[ \t]+)?(`{3,}(?=[^`]*$)|~{3,})/u;
// Lines that start a new block, which an inline code span cannot run across.
const BLOCK_BREAK = /(\n[ \t]*(?=\n)|\n(?=[ \t]*(?:#{1,6} |\||[-*+] |\d+[.)] )))/u;
const INLINE_CODE = /(?<![\\`])(`+)(?!`)([\s\S]*?[^`])\1(?!`)/gu;

// Swaps fenced blocks and inline code for placeholders, so that no rewrite can
// reach into a code sample. restore() puts them back byte for byte.
export function maskCode(source) {
  const saved = [];
  const hold = (code) => `${OPEN}${saved.push(code) - 1}${CLOSE}`;
  const lines = [];
  let fence = null;
  for (const line of source.split("\n")) {
    if (fence) {
      fence.lines.push(line);
      const end = /^[ \t]*(?:>[ \t]*)*(`{3,}|~{3,})[ \t]*$/u.exec(line)?.[1];
      if (end?.startsWith(fence.marker)) {
        lines.push(hold(fence.lines.join("\n")));
        fence = null;
      }
      continue;
    }
    const marker = FENCE.exec(line)?.[1];
    if (marker) fence = { marker, lines: [line] };
    else lines.push(line);
  }
  if (fence) throw new Error(`unclosed code fence: ${fence.lines[0].trim()}`);
  const text = lines
    .join("\n")
    .split(BLOCK_BREAK)
    .map((block) => block.replace(INLINE_CODE, hold))
    .join("");
  const restore = (value) =>
    value.replace(/\uE000(\d+)\uE001/gu, (_, index) => restore(saved[Number(index)]));
  return { text, restore };
}

function absoluteLink(target, pageUrl) {
  if (target.startsWith("#")) return `${pageUrl}${target}`;
  // Root-relative docs links are written against the docs basePath.
  return `${DOCS_URL}${target.replace(/^\/(?=$|[?#])/u, "")}`;
}

function note(indent, attributes, body) {
  const attribute = (name) => new RegExp(`\\s${name}="([^"]*)"`, "u").exec(attributes)?.[1];
  const type = attribute("type") ?? "info";
  const label = NOTE_LABELS[type];
  if (!label) throw new Error(`unknown Callout type "${type}"`);
  const title = attribute("title");
  const content = body.replace(/^\s*\n|\s+$/gu, "").trimStart();
  if (title) return `${indent}**${label}: ${title}**\n\n${indent}${content}`;
  // A list, table or code block has to start on its own line.
  const block = /^(?:\uE000|[-*+] |\d+[.)] |\||#|>)/u.test(content);
  return `${indent}**${label}:**${block ? `\n\n${indent}` : " "}${content}`;
}

export function convertBody(source, pageUrl) {
  const { text, restore } = maskCode(source);
  const converted = text
    .replace(/\{\/\*[\s\S]*?\*\/\}/gu, "")
    // MDX only reads import and export as code at the start of a block.
    .replace(
      /(?<=^|\n\n)(?:import\s+(?:["'{*]|\w[^\n]*\sfrom\s)|export\s+(?:default|const|let|var|function|class|async|\{|\*))(?:[^\n]|\n(?!\n))*/gu,
      "",
    )
    // Fumadocs custom heading anchors are not Markdown.
    .replace(/^(#{1,6} .*?)[ \t]+\[#[\w-]+\]$/gmu, "$1")
    .replace(
      /^([ \t]*)<Callout((?:\s+(?:type|title)="[^"]*")*)\s*>([\s\S]*?)<\/Callout>/gmu,
      (_, indent, attributes, body) => note(indent, attributes, body),
    );
  const component = /(?<!\\)<(?!https?:\/\/[^\s<>]*>)[A-Za-z/!>][^\n]{0,40}/u.exec(converted);
  if (component) throw new Error(`unhandled JSX or HTML outside code: ${restore(component[0])}`);
  // These would point at the wrong place from /llms-full.txt.
  const relative =
    /(?:\]\(\s*<?|^[ \t]{0,3}\[[^\]\n]+\]:[ \t]*<?)(?![a-z][a-z\d+.-]*:|[/#])[^\s)>]+/imu.exec(converted);
  if (relative) throw new Error(`relative link, write it as /page: ${restore(relative[0])}`);
  const linked = converted
    .replace(
      /(\]\(\s*<?)((?:\/(?!\/)|#)[^\s)>]*)/gu,
      (_, open, target) => `${open}${absoluteLink(target, pageUrl)}`,
    )
    .replace(
      /^([ \t]{0,3}\[[^\]\n]+\]:[ \t]*<?)((?:\/(?!\/)|#)[^\s>]*)/gmu,
      (_, open, target) => `${open}${absoluteLink(target, pageUrl)}`,
    )
    .replace(/\n{3,}/gu, "\n\n")
    .trim();
  return restore(linked);
}

export function parsePage(source) {
  const match = /^---\n([\s\S]*?)\n---\n/u.exec(source);
  if (!match) throw new Error("missing frontmatter");
  const field = (name) => {
    const value = new RegExp(`^${name}:[ \\t]*(.+?)[ \\t]*$`, "mu").exec(match[1])?.[1];
    if (!value) throw new Error(`frontmatter has no ${name}`);
    if (/^[>|]/u.test(value)) throw new Error(`frontmatter ${name} must be on one line`);
    return value.replace(/^(["'])(.*)\1$/u, "$2");
  };
  return {
    title: field("title"),
    description: field("description"),
    body: source.slice(match[0].length),
  };
}

// meta.json sets the order. A page missing from either side fails the build, so
// a new page cannot be left out of the file unnoticed.
export function orderedSlugs(docsDir) {
  const { pages } = JSON.parse(fs.readFileSync(path.join(docsDir, "meta.json"), "utf8"));
  const files = fs
    .readdirSync(docsDir, { recursive: true })
    .filter((name) => /\.mdx?$/u.test(name))
    // The site also serves .md pages. Keeping that extension makes them fail as unlisted.
    .map((name) => name.replace(/\.mdx$/u, ""));
  const unlisted = files.filter((slug) => !pages.includes(slug)).sort();
  if (unlisted.length > 0) throw new Error(`not listed in meta.json: ${unlisted.join(", ")}`);
  const missing = pages.filter((slug) => !files.includes(slug));
  if (missing.length > 0) throw new Error(`listed in meta.json with no file: ${missing.join(", ")}`);
  return pages;
}

export const pageUrlFor = (slug) => (slug === "index" ? DOCS_URL : `${DOCS_URL}/${slug}`);

export function buildLlmsFull({ docsDir = DOCS_DIR, llmsTxt = LLMS_TXT } = {}) {
  const summary = fs
    .readFileSync(llmsTxt, "utf8")
    .split("\n")
    .find((line) => line.startsWith("> "));
  if (!summary) throw new Error(`no description line in ${llmsTxt}`);
  const header = `# Portwing\n\n${summary}\n\nThis is the full text of the current Portwing docs. Page index: ${ORIGIN}/llms.txt\n`;
  const pages = orderedSlugs(docsDir).map((slug) => {
    const url = pageUrlFor(slug);
    try {
      const page = parsePage(fs.readFileSync(path.join(docsDir, `${slug}.mdx`), "utf8"));
      return `---\n\n# ${page.title}\n\nSource: ${url}\n\n> ${page.description}\n\n${convertBody(page.body, url)}\n`;
    } catch (error) {
      throw new Error(`${slug}.mdx: ${error.message}`, { cause: error });
    }
  });
  return [header, ...pages].join("\n");
}

function main() {
  const outputDir = path.join(PROJECT_DIR, "out");
  const target = process.argv[2] ?? path.join(outputDir, "llms-full.txt");
  if (!process.argv[2] && !fs.existsSync(outputDir)) {
    throw new Error(`static output not found: ${outputDir}; run next build first`);
  }
  fs.writeFileSync(target, buildLlmsFull());
}

if (process.argv[1] && path.resolve(process.argv[1]) === SCRIPT_FILE) {
  main();
}
