// SPDX-License-Identifier: MIT

import { loader } from "fumadocs-core/source";
import { defineDocs } from "fumadocs-mdx/macro";
import { slugsForPath } from "./docs-versions";

const docs = defineDocs({ dir: "content/docs" });

export const source = loader(docs.toFumadocsSource(), {
  baseUrl: "/",
  // content/docs/current/ serves at the site root of /docs, so existing URLs stay put.
  slugs: (file) => slugsForPath(file.path),
});

export function getDocsPage(slugs?: string[]) {
  return source.getPage(slugs);
}
