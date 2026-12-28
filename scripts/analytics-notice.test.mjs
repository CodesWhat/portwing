// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

function footerText(app) {
  const url = new URL(`../${app}/src/components/footer.tsx`, import.meta.url);
  return readFileSync(url, "utf8").replace(/\s+/gu, " ");
}

const SHARED = [
  "PostHog analytics, with no cookies",
  "page views, when you leave a page, page speed",
  "clicks on some docs, GitHub and Discord links",
  "page path, referring domain and any utm campaign labels",
  "To count daily visitors, PostHog hashes your IP address and browser's user agent with a salt that changes every day, and doesn't keep either one with the event.",
  "Nothing's sent if you have Do Not Track or Global Privacy Control on",
];

test("the marketing footer says what analytics records", () => {
  const text = footerText("website");
  for (const phrase of [
    ...SHARED,
    "install tab switches and install commands you select and copy",
  ]) {
    assert.ok(text.includes(phrase), phrase);
  }
});

test("the docs footer says what analytics records, without the home page install events", () => {
  const text = footerText("docs");
  for (const phrase of SHARED) assert.ok(text.includes(phrase), phrase);
  assert.doesNotMatch(text, /install (tab|command)/u);
});
