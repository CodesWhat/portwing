// SPDX-License-Identifier: MIT

import { createElement, type ReactNode } from "react";

/** Renders markdown backtick spans as <code>. An unmatched backtick stays as typed. */
export function inlineCode(text: string): ReactNode[] {
  return text
    .split(/`([^`]+)`/)
    .map((part, i) => (i % 2 ? createElement("code", { key: i }, part) : part));
}
