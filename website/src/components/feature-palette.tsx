// SPDX-License-Identifier: MIT

"use client";

import { useEffect, useRef, useState } from "react";
import { type FeatureCategory, features } from "@/app/data/features";
import { Ic } from "@/components/icons";
import { inlineCode } from "@/lib/inline-code";

const GROUPS: { id: FeatureCategory; label: string; tone: string }[] = [
  { id: "security", label: "Security", tone: "t-danger" },
  { id: "control", label: "Control", tone: "t-alt" },
  { id: "operations", label: "Operations", tone: "t-warning" },
];

// Backticks mark code spans, so neither side of a search has to include them.
const plain = (text: string) => text.replaceAll("`", "").toLowerCase();

const searchText = (feature: (typeof features)[number]) =>
  plain(`${feature.title} ${feature.description} ${feature.category}`);

/** Searchable capability list. Filters as you type. */
export function FeaturePalette() {
  const [query, setQuery] = useState("");
  const input = useRef<HTMLInputElement>(null);

  // Cmd/Ctrl+K focuses the search, unless the user is already typing in some other field.
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (!(event.metaKey || event.ctrlKey) || event.key.toLowerCase() !== "k") return;
      const target = event.target as HTMLElement | null;
      const typing =
        Boolean(target?.isContentEditable) || Boolean(target?.closest("input, textarea, select"));
      if (typing && target !== input.current) return;
      event.preventDefault();
      input.current?.focus();
      input.current?.select();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  const needle = plain(query.trim());
  const visible = features.filter((feature) => !needle || searchText(feature).includes(needle));

  const onKeyDown = (event: React.KeyboardEvent<HTMLInputElement>) => {
    if (event.key === "Escape") {
      setQuery("");
      input.current?.blur();
    }
  };

  return (
    <div className="pal" role="search">
      <div className="pal-in">
        <Ic name="magnifying-glass" />
        <input
          ref={input}
          id="q"
          type="search"
          placeholder="Search capabilities…"
          aria-label="Search capabilities"
          autoComplete="off"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
          onKeyDown={onKeyDown}
        />
        <span aria-hidden="true">
          <kbd>⌘K</kbd>
        </span>
      </div>
      {/* The list scrolls inside its box, so it takes focus for keyboard scrolling. */}
      <ul id="plist" aria-label="Capabilities" tabIndex={0}>
        {GROUPS.map((group) => {
          const items = features.filter((feature) => feature.category === group.id);
          const shown = items.filter((feature) => visible.includes(feature));
          return [
            <li
              key={`${group.id}-h`}
              className="gh micro"
              aria-hidden="true"
              hidden={!shown.length}
            >
              {group.label}
            </li>,
            ...items.map((feature) => {
              const hidden = !visible.includes(feature);
              return (
                <li key={feature.title} className={`it ${group.tone}`} hidden={hidden}>
                  <span className="tn">
                    <Ic name={feature.icon} />
                  </span>
                  <span>
                    <span className="hd2">
                      <b>{feature.title}</b>
                      <span className={`chip ${group.tone}`}>{group.id}</span>
                    </span>
                    <span className="d">{inlineCode(feature.description)}</span>
                  </span>
                </li>
              );
            }),
          ];
        })}
      </ul>
      {visible.length === 0 ? (
        <div className="empty" id="pempty">
          <p>No capabilities match "{query}"</p>
          <button
            type="button"
            className="btn"
            onClick={() => {
              setQuery("");
              input.current?.focus();
            }}
          >
            Clear search
          </button>
        </div>
      ) : null}
      <div className="pal-f">
        <span id="pcount" aria-live="polite">
          {visible.length} of {features.length} capabilities
        </span>
        <span aria-hidden="true">
          <kbd>esc</kbd> clear
        </span>
      </div>
    </div>
  );
}
