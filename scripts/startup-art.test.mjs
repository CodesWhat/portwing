// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";

import { STARTUP_ART } from "../website/src/components/startup-art.ts";
import { TERM_SCENES } from "../website/src/components/terminal-scenes.ts";
import { generate, parseArt, TARGET } from "./startup-art.mjs";

const fg = "\x1b[38;2;1;2;3m";
const bg = "\x1b[48;2;250;251;252m";

test("the generated file is current", () => {
  assert.equal(fs.readFileSync(TARGET, "utf8"), generate());
});

test("every row matches the recorded start scene, in order", () => {
  const start = TERM_SCENES.find((scene) => scene.id === "start");
  const recorded = start.events.map((event) => event.s).filter((s) => /[▀▄]/u.test(s));
  assert.deepEqual(
    STARTUP_ART.map((row) => row.text),
    recorded,
  );
});

test("spaces carry no colors", () => {
  assert.deepEqual(parseArt(`\x1b[0m \x1b[0m \n`), [{ text: "  ", colors: "" }]);
});

test("an upper half block takes the foreground on top and leaves the bottom clear", () => {
  assert.deepEqual(parseArt(`\x1b[49m${fg}▀`), [{ text: "▀", colors: "010203-" }]);
});

test("an upper half block takes the background on the bottom", () => {
  assert.deepEqual(parseArt(`${bg}${fg}▀`), [{ text: "▀", colors: "010203fafbfc" }]);
});

test("a lower half block takes the foreground on the bottom", () => {
  assert.deepEqual(parseArt(`${fg}▄`), [{ text: "▄", colors: "-010203" }]);
});

test("49 clears the background and 0 clears both", () => {
  assert.deepEqual(parseArt(`${bg}${fg}▀\x1b[49m▀`), [
    { text: "▀▀", colors: "010203fafbfc010203-" },
  ]);
  assert.throws(() => parseArt(`${fg}\x1b[0m▀`), /unsupported cell/u);
});
