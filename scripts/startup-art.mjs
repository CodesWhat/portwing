// SPDX-License-Identifier: MIT

// Turns the truecolor banner the binary embeds into data for the website's recorded terminal.
//
//   node scripts/startup-art.mjs           # rewrite the generated file
//   node scripts/startup-art.mjs --check   # exit 1 if the generated file is stale

import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";

const SCRIPT_FILE = fileURLToPath(import.meta.url);
const ROOT = path.resolve(path.dirname(SCRIPT_FILE), "..");
const SOURCE = path.join(ROOT, "internal/banner/portwing.ans");
export const TARGET = path.join(ROOT, "website/src/components/startup-art.ts");

function hex(channels) {
  return channels.map((value) => Number(value).toString(16).padStart(2, "0")).join("");
}

// One row per line of art. `colors` is a top half then a bottom half for every non-space cell,
// each 6 hex digits or "-" for transparent.
export function parseArt(ansi) {
  let fg = "-";
  let bg = "-";
  return ansi
    .replace(/\n+$/u, "")
    .split("\n")
    .map((line) => {
      let text = "";
      let colors = "";
      // biome-ignore lint/suspicious/noControlCharactersInRegex: ANSI escapes start with ESC
      for (const [, sgr, cell] of line.matchAll(/\x1b\[([0-9;]*)m|([\s\S])/gu)) {
        if (cell === undefined) {
          const codes = sgr.split(";");
          if (sgr === "0") {
            fg = "-";
            bg = "-";
          } else if (sgr === "49") bg = "-";
          else if (codes.length === 5 && codes[0] === "38" && codes[1] === "2") {
            fg = hex(codes.slice(2));
          } else if (codes.length === 5 && codes[0] === "48" && codes[1] === "2") {
            bg = hex(codes.slice(2));
          } else throw new Error(`unsupported SGR sequence: ${sgr}`);
          continue;
        }
        text += cell;
        if (cell === " ") continue;
        if (cell === "▀" && fg !== "-") colors += fg + bg;
        else if (cell === "▄" && fg !== "-" && bg === "-") colors += `-${fg}`;
        else throw new Error(`unsupported cell: ${cell}`);
      }
      return { text, colors };
    });
}

// Laid out the way biome formats it, so the generated file passes the format check.
export function renderModule(rows) {
  const entries = rows.map(({ text, colors }) => {
    const inline = `    colors: ${JSON.stringify(colors)},`;
    const value = inline.length > 100 ? `    colors:\n      ${JSON.stringify(colors)},` : inline;
    return `  {\n    text: ${JSON.stringify(text)},\n${value}\n  },\n`;
  });
  return `// SPDX-License-Identifier: MIT

// Generated from internal/banner/portwing.ans, don't edit.
// Regenerate with: node scripts/startup-art.mjs
// colors: a top then a bottom half for each non-space cell, 6 hex digits or "-" (transparent).

export const STARTUP_ART: { text: string; colors: string }[] = [
${entries.join("")}];
`;
}

export function generate() {
  return renderModule(parseArt(fs.readFileSync(SOURCE, "utf8")));
}

function main(args) {
  const wanted = generate();
  if (!args.includes("--check")) {
    fs.writeFileSync(TARGET, wanted);
    return;
  }
  const current = fs.existsSync(TARGET) ? fs.readFileSync(TARGET, "utf8") : "";
  if (current !== wanted) {
    process.stderr.write(
      `${path.relative(ROOT, TARGET)} is stale, run node scripts/startup-art.mjs\n`,
    );
    process.exitCode = 1;
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === SCRIPT_FILE) main(process.argv.slice(2));
