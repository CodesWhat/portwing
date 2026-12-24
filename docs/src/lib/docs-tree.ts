// SPDX-License-Identifier: MIT

import type { Folder, Item, Node, Root } from "fumadocs-core/page-tree";
import { archiveVersionOf } from "./docs-versions.ts";

// The sidebar, the version switcher, breadcrumbs and previous/next all read the
// page tree on the client, and every exported page carries it. The versions
// repeat the same pages, so the tree crosses to the client packed: each page is
// stored once, relative to its version, and a version is a list of indexes.
//
// The whole tree has to reach every page. The layout that holds the sidebar
// cannot know which page it renders, and a layout under [[...slug]] is remounted
// on each navigation, which drops sidebar focus, scroll and collapse state.

export interface PackedTree {
  /** The root node's own fields. */
  root: Omit<Root, "children">;
  /** Every distinct top-level node of a version, in version-relative form. */
  nodes: Node[];
  /** One per child of the root: its own fields and its children in `nodes`. */
  versions: { folder: Omit<Folder, "children">; children: number[] }[];
}

// Marks an `$id` or `url` that was stored relative to its version.
const RELATIVE = "~";

type Rebase = (node: Node) => Node;

function mapNode(node: Node, rebase: Rebase): Node {
  const mapped = rebase(node);
  if (mapped.type !== "folder") return mapped;
  return {
    ...mapped,
    ...(mapped.index && { index: mapNode(mapped.index, rebase) as Item }),
    children: mapped.children.map((child) => mapNode(child, rebase)),
  };
}

// A version's directory and the URL its pages sit under. current/ is the folder
// without a URL segment of its own.
function basesOf(dir: string) {
  return { dir: `${dir}/`, url: archiveVersionOf(`${dir}/`) ? `/${dir}` : "" };
}

function relativize({ dir, url }: ReturnType<typeof basesOf>): Rebase {
  return (node) => {
    // `$ref` points at source files and is only read on the server.
    const { $ref: _, ...copy } = node as Node & { $ref?: unknown };
    if (copy.$id?.startsWith(dir)) copy.$id = RELATIVE + copy.$id.slice(dir.length);
    if (copy.type === "page") {
      if (copy.url === (url || "/")) copy.url = RELATIVE;
      else if (copy.url.startsWith(`${url}/`)) copy.url = RELATIVE + copy.url.slice(url.length);
    }
    return copy;
  };
}

function absolutize({ dir, url }: ReturnType<typeof basesOf>): Rebase {
  return (node) => {
    const copy = { ...node };
    if (copy.$id?.startsWith(RELATIVE)) copy.$id = dir + copy.$id.slice(RELATIVE.length);
    if (copy.type === "page" && copy.url.startsWith(RELATIVE)) {
      copy.url = url + copy.url.slice(RELATIVE.length) || "/";
    }
    return copy;
  };
}

export function packTree(tree: Root): PackedTree {
  const { children, $ref: _, ...root } = tree as Root & { $ref?: unknown };
  const nodes: Node[] = [];
  const seen = new Map<string, number>();

  const versions = children.map((child) => {
    if (child.type !== "folder" || !child.root) {
      throw new Error(`docs tree: expected a version folder, found ${child.type}`);
    }
    const { children: pages, $ref: __, ...folder } = child as Folder & { $ref?: unknown };
    const rebase = relativize(basesOf(folder.$id as string));
    return {
      folder,
      children: pages.map((page) => {
        const relative = mapNode(page, rebase);
        const key = JSON.stringify(relative);
        let at = seen.get(key);
        if (at === undefined) {
          at = nodes.push(relative) - 1;
          seen.set(key, at);
        }
        return at;
      }),
    };
  });

  return { root, nodes, versions };
}

export function unpackTree({ root, nodes, versions }: PackedTree): Root {
  return {
    ...root,
    children: versions.map(({ folder, children }) => {
      const rebase = absolutize(basesOf(folder.$id as string));
      return { ...folder, children: children.map((at) => mapNode(nodes[at] as Node, rebase)) };
    }),
  };
}
