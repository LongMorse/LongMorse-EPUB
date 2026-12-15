import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import {
  type CatalogTreeNode,
  type ClientToWorkerMessage,
  type WorkerToClientMessage,
  buildCatalogTree,
  createWorkerHandler,
} from "../worker.js";
import { buildMinimalEpub } from "./helpers/zip_builder.js";

const STATIC_MODULE_IMPORT_RE = /\b(?:import|export)\s+(?:[^'"]*?\s+from\s+)?["']([^"']+)["']/gm;
const DYNAMIC_IMPORT_RE = /\bimport\s*\(\s*["']([^"']+)["']\s*\)/g;

function toArrayBuffer(u8: Uint8Array): ArrayBuffer {
  return u8.buffer.slice(u8.byteOffset, u8.byteOffset + u8.byteLength) as ArrayBuffer;
}

function makeSampleMultiPartEpub(): Uint8Array {
  return buildMinimalEpub([
    {
      name: "META-INF/container.xml",
      data: `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="EPUB/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`,
    },
    {
      name: "EPUB/content.opf",
      data: `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0">
  <metadata><dc:title>Worker Book</dc:title><dc:language>en</dc:language></metadata>
  <manifest>
    <item id="nav" href="toc.xhtml" media-type="application/xhtml+xml" properties="nav"/>
    <item id="preface" href="preface.xhtml" media-type="application/xhtml+xml"/>
    <item id="c1" href="part1/ch.xhtml" media-type="application/xhtml+xml"/>
    <item id="c2" href="part2/ch.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine>
    <itemref idref="preface"/>
    <itemref idref="c1"/>
    <itemref idref="c2"/>
  </spine>
</package>`,
    },
    {
      name: "EPUB/toc.xhtml",
      data: `<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops"><body><nav epub:type="toc"><ol>
        <li><a href="preface.xhtml">Preface</a></li>
        <li><span>Part I</span><ol><li><a href="part1/ch.xhtml">Chapter A</a></li></ol></li>
        <li><span>Part II</span><ol><li><a href="part2/ch.xhtml">Chapter B</a></li></ol></li>
      </ol></nav></body></html>`,
    },
    { name: "EPUB/preface.xhtml", data: `<html><body epub:type="frontmatter"><p>Preface text.</p></body></html>` },
    { name: "EPUB/part1/ch.xhtml", data: `<html><body><p>Alpha content.</p></body></html>` },
    { name: "EPUB/part2/ch.xhtml", data: `<html><body><p>Beta content.</p></body></html>` },
  ]);
}

test("architecture boundary: web/epub has zero LongMorse/worker/node imports & dist worker has zero bare specifiers", () => {
  const repoRoot = path.resolve(import.meta.dirname, "../../..");
  const epubDir = path.join(repoRoot, "web/epub");
  for (const name of readdirSync(epubDir)) {
    if (!name.endsWith(".ts")) continue;
    const src = readFileSync(path.join(epubDir, name), "utf8");
    assert.ok(!src.includes("../worker"), `${name} must not import ../worker`);
    assert.ok(!/["']node:/.test(src), `${name} must not import node built-ins`);
    assert.ok(!/\bself\b/.test(src), `${name} must not reference worker self`);
    assert.ok(!/\bpostMessage\b/.test(src), `${name} must not call postMessage`);
    assert.ok(!src.includes("WritableStream"), `${name} must use Parser only, not WritableStream`);
  }

  const bundleText = readFileSync(path.join(repoRoot, "web/dist/worker.js"), "utf8");
  for (const match of bundleText.matchAll(STATIC_MODULE_IMPORT_RE)) {
    const spec = match[1];
    assert.ok(spec.startsWith("./") || spec.startsWith("../") || spec.startsWith("/"), `Bare specifier: ${spec}`);
  }
  for (const match of bundleText.matchAll(DYNAMIC_IMPORT_RE)) {
    const spec = match[1];
    assert.ok(spec.startsWith("./") || spec.startsWith("../") || spec.startsWith("/"), `Bare dynamic import: ${spec}`);
  }
  assert.ok(!/\beval\s*\(/.test(bundleText), "Worker bundle must not call eval()");
  assert.ok(!/\bnew\s+Function\s*\(/.test(bundleText), "Worker bundle must not call new Function()");
  assert.ok(!/\brequire\s*\(/.test(bundleText), "Worker bundle must not call require()");
});

test("worker handler supports parseStream & parseLocalFile with 1-in-flight emitAck and depth-2 grouping", async () => {
  const epub = makeSampleMultiPartEpub();
  const outbound: WorkerToClientMessage[] = [];
  let dispatcher!: (msg: ClientToWorkerMessage) => Promise<void>;

  dispatcher = createWorkerHandler((msg) => {
    outbound.push(msg);
    if (msg.type === "emitDocument") {
      queueMicrotask(() => {
        void dispatcher({
          type: "emitAck",
          importId: msg.importId,
          unitId: msg.document.unitId,
        });
      });
    }
  });

  // 1. parseStream with MIME params & collision-free filenames (part1/ch.xhtml & part2/ch.xhtml)
  await dispatcher({
    type: "parseStream",
    importId: "imp-stream-1",
    pluginId: "epub",
    contentType: "Application/EPUB+ZIP; charset=binary",
    buffer: toArrayBuffer(epub),
    metadata: { workId: "samples/demo", workTitle: "Demo Book" },
  });

  const emittedDocs = outbound.filter((m) => m.type === "emitDocument");
  const complete = outbound.find((m) => m.type === "parseComplete");
  assert.equal(emittedDocs.length, 3);
  assert.ok(complete && complete.type === "parseComplete");
  // Same basename in different dirs produce distinct collision-free u-0002-ch and u-0003-ch IDs.
  assert.notEqual(emittedDocs[1].document.unitId, emittedDocs[2].document.unitId);
  assert.equal(emittedDocs[0].document.blocks[0]?.blockId, "b-0001");
  assert.equal((emittedDocs[0].document as { header?: unknown }).header, undefined);

  // At depth 2, leading ungrouped frontmatter was wrapped into "Front Matter" so zero units have parentId: null.
  assert.equal(complete.catalogTree.length, 3);
  assert.ok(complete.catalogTree.every((n) => n.kind === "group"));
  assert.equal(complete.catalogTree[0].title, "Front Matter");
  for (const g of complete.catalogTree) {
    assert.equal(g.workId, "samples/demo");
    assert.equal((g as { pluginRef?: unknown }).pluginRef, undefined);
    assert.ok((g.byteSizeEstimate ?? 0) > 0);
  }

  // 2. parseLocalFile with uppercase .EPUB omits workId on CatalogTreeNode and preserves workTitle
  outbound.length = 0;
  const file = new File([toArrayBuffer(epub)], "MY-LOCAL.EPUB", { type: "application/epub+zip" });
  await dispatcher({
    type: "parseLocalFile",
    importId: "imp-local-2",
    pluginId: "epub",
    file,
    extension: ".EPUB",
  });
  const localComplete = outbound.find((m) => m.type === "parseComplete");
  assert.ok(localComplete && localComplete.type === "parseComplete");
  const checkLocalNode = (n: CatalogTreeNode): void => {
    assert.equal(n.workId, undefined);
    assert.equal(n.workTitle, "Worker Book");
    assert.equal((n as { pluginRef?: unknown }).pluginRef, undefined);
    n.children?.forEach(checkLocalNode);
  };
  localComplete.catalogTree.forEach(checkLocalNode);
});

test("worker handler handles cancelImport race-free and ignores unknown/completed cancelImport", async () => {
  const epub = makeSampleMultiPartEpub();
  const outbound: WorkerToClientMessage[] = [];
  let dispatcher!: (msg: ClientToWorkerMessage) => Promise<void>;
  let sentCancel = false;

  dispatcher = createWorkerHandler((msg) => {
    outbound.push(msg);
    if (msg.type === "emitDocument" && !sentCancel) {
      sentCancel = true;
      queueMicrotask(() => {
        void dispatcher({ type: "cancelImport", importId: msg.importId });
      });
    }
  });

  await dispatcher({
    type: "parseStream",
    importId: "imp-cancel-1",
    pluginId: "epub",
    contentType: "application/epub+zip",
    buffer: toArrayBuffer(epub),
    metadata: {},
  });

  const terminal = outbound.filter((m) => m.type === "parseError" || m.type === "parseComplete");
  assert.equal(terminal.length, 1);
  assert.equal(terminal[0].type, "parseError");
  if (terminal[0].type === "parseError") {
    assert.equal(terminal[0].code, "cancelled");
  }

  // Subsequent cancelImport for completed or unknown import is a silent no-op.
  await dispatcher({ type: "cancelImport", importId: "imp-cancel-1" });
  await dispatcher({ type: "cancelImport", importId: "unknown-id" });
  assert.equal(outbound.filter((m) => m.type === "parseError").length, 1);

  // Unexpected non-EpubError throw inside reader maps cleanly to parseError("internal_error").
  outbound.length = 0;
  const throwingFile = {
    name: "boom.epub",
    size: 1024,
    slice() {
      throw new TypeError("simulated I/O failure");
    },
  } as unknown as File;
  await dispatcher({
    type: "parseLocalFile",
    importId: "imp-boom",
    pluginId: "epub",
    file: throwingFile,
    extension: ".epub",
  });
  assert.equal(outbound.length, 1);
  assert.equal(outbound[0].type, "parseError");
  if (outbound[0].type === "parseError") {
    assert.equal(outbound[0].code, "internal_error");
  }
});

test("buildCatalogTree flattens depth>=3, unwraps single-group trees, and wraps ungrouped bodymatter", () => {
  const deepTree = buildCatalogTree(
    [
      {
        id: "g1",
        kind: "group",
        title: "Book Wrapper",
        children: [
          { id: "u1", kind: "unit", title: "Prologue", spineIndex: 0, unitSlug: "pro", byteSizeEstimate: 10 },
          {
            id: "g2",
            kind: "group",
            title: "Volume 1",
            children: [
              {
                id: "g3",
                kind: "group",
                title: "Nested Part",
                children: [
                  { id: "u2", kind: "unit", title: "Ch 1", spineIndex: 1, unitSlug: "c1", byteSizeEstimate: 20 },
                ],
              },
            ],
          },
          {
            id: "g4",
            kind: "group",
            title: "Volume 2",
            children: [
              { id: "u3", kind: "unit", title: "Ch 2", spineIndex: 2, unitSlug: "c2", byteSizeEstimate: 30 },
            ],
          },
        ],
      },
    ],
    { workIdPrefix: "local:test", workTitle: "Test" },
  );

  assert.equal(deepTree.length, 3);
  assert.ok(deepTree.every((n) => n.kind === "group"));
  assert.equal(deepTree[0].title, "Prologue"); // ungrouped bodymatter wrapped
  assert.equal(deepTree[1].title, "Volume 1");
  assert.equal(deepTree[1].children?.[0].title, "Ch 1"); // flattened depth >= 3

  // Single group unwraps cleanly to flat depth-1 list.
  const singleGroup = buildCatalogTree(
    [
      {
        id: "only",
        kind: "group",
        title: "Only Part",
        children: [
          { id: "u1", kind: "unit", title: "One", spineIndex: 0, unitSlug: "one" },
          { id: "u2", kind: "unit", title: "Two", spineIndex: 1, unitSlug: "two" },
        ],
      },
    ],
    { workIdPrefix: "local:single", workTitle: "Single" },
  );
  assert.equal(singleGroup.length, 2);
  assert.ok(singleGroup.every((n) => n.kind === "unit"));
});
