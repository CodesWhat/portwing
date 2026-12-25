// SPDX-License-Identifier: MIT

/**
 * One icon from the website's sprite, served at the origin root as /icons.svg, so it stays out of
 * every docs page's HTML and RSC payload. `name` is a Phosphor id ("book-open").
 */
export function Ic({ name, className }: { name: string; className?: string }) {
  return (
    <svg className={className ? `ic ${className}` : "ic"} aria-hidden="true" focusable="false">
      <use href={`/icons.svg#ph-${name}`} />
    </svg>
  );
}
