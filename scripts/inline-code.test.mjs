import assert from "node:assert/strict";
import test from "node:test";

import { inlineCode } from "../website/src/lib/inline-code.ts";

const shape = (text) =>
  inlineCode(text).map((node) =>
    typeof node === "string" ? node : { [node.type]: node.props.children },
  );

test("backtick spans become code elements", () => {
  assert.deepEqual(shape("Set `read_only` and `cap_drop: ALL`."), [
    "Set ",
    { code: "read_only" },
    " and ",
    { code: "cap_drop: ALL" },
    ".",
  ]);
});

test("text without backticks is left alone", () => {
  assert.deepEqual(shape("plain text"), ["plain text"]);
});

test("an unmatched backtick stays literal", () => {
  assert.deepEqual(shape("a ` b"), ["a ` b"]);
  assert.deepEqual(shape("`a` then ` b"), ["", { code: "a" }, " then ` b"]);
});
