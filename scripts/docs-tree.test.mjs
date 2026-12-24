// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import test from "node:test";
import { packTree, unpackTree } from "../docs/src/lib/docs-tree.ts";

function page(dir, slug, name = slug || "Introduction") {
  const base = dir === "current" ? "" : `/${dir}`;
  const file = `${dir}/${slug || "index"}.mdx`;
  return {
    $id: file,
    $ref: file,
    type: "page",
    name,
    description: `About ${name}.`,
    url: slug ? `${base}/${slug}` : base || "/",
  };
}

function version(dir, title, slugs) {
  return {
    type: "folder",
    $id: dir,
    $ref: { folder: dir, meta: `${dir}/meta.json` },
    name: title,
    root: true,
    children: slugs.map((slug) => page(dir, slug)),
  };
}

function tree(...versions) {
  return { $id: "root", $ref: { folder: "" }, name: "Docs", children: versions };
}

const SLUGS = ["", "installation", "authentication"];

// What the client needs: the tree without the server-only `$ref`.
function served(source) {
  return JSON.parse(JSON.stringify(source, (key, value) => (key === "$ref" ? undefined : value)));
}

test("every version unpacks to the tree the loader built", () => {
  const source = tree(
    version("current", "v1.9", [...SLUGS, "mcp-server"]),
    version("v1.8", "v1.8", SLUGS),
    version("v0.9", "v0.9", ["", "authentication", "installation"]),
  );
  assert.deepEqual(unpackTree(JSON.parse(JSON.stringify(packTree(source)))), served(source));
});

test("nested folders and separators survive the round trip", () => {
  const source = tree(version("current", "v1.9", [""]), version("v1.8", "v1.8", [""]));
  for (const folder of source.children) {
    folder.children.push(
      { $id: `${folder.$id}#separator`, type: "separator", name: "More" },
      {
        $id: `${folder.$id}/guides`,
        type: "folder",
        name: "Guides",
        index: page(folder.$id, "guides"),
        children: [page(folder.$id, "guides/edge")],
      },
    );
  }
  assert.deepEqual(unpackTree(packTree(source)), served(source));
});

test("a page that differs between versions keeps each version's text", () => {
  const source = tree(version("current", "v1.9", SLUGS), version("v1.8", "v1.8", SLUGS));
  source.children[1].children[1].name = "Install";
  const unpacked = unpackTree(packTree(source));
  assert.equal(unpacked.children[0].children[1].name, "installation");
  assert.equal(unpacked.children[1].children[1].name, "Install");
});

test("packing does not mutate the loader's tree", () => {
  const source = tree(version("current", "v1.9", SLUGS), version("v1.8", "v1.8", SLUGS));
  const before = structuredClone(source);
  packTree(source);
  assert.deepEqual(source, before);
});

test("a repeated archive adds its index and a list, not its pages", () => {
  const one = [version("current", "v1.9", SLUGS), version("v1.8", "v1.8", SLUGS)];
  const packed = packTree(tree(...one));
  const more = packTree(tree(...one, version("v1.7", "v1.7", SLUGS)));
  assert.equal(more.nodes.length, packed.nodes.length);
  assert.ok(JSON.stringify(more).length - JSON.stringify(packed).length < 120);
  assert.doesNotMatch(JSON.stringify(more), /\/v1\.[78]\//u);
});

test("a top-level page outside a version folder fails the build", () => {
  assert.throws(() => packTree(tree(page("current", "stray"))), /expected a version folder/u);
});
