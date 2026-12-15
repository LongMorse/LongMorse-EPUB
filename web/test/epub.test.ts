import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import {
  EpubError,
  type EpubTocNode,
  createArrayBufferReader,
  createBlobReader,
  openZip,
  parseEpub,
  resolveArchiveUri,
} from "../epub/index.js";
import { buildMinimalEpub, buildZip } from "./helpers/zip_builder.js";

function containerXml(opfPath = "EPUB/content.opf"): string {
  return `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="${opfPath}" media-type="application/oebps-package+xml"/></rootfiles></container>`;
}

function toArrayBuffer(u8: Uint8Array): ArrayBuffer {
  return u8.buffer.slice(u8.byteOffset, u8.byteOffset + u8.byteLength) as ArrayBuffer;
}

test("epub ZIP security & boundary limits", async () => {
  // 1. > 50 MiB compressed limit without allocating 50 MiB RAM.
  await assert.rejects(
    () =>
      openZip({
        byteLength: 52_428_801,
        readRange: async () => new Uint8Array(0),
      }),
    (err: unknown) => err instanceof EpubError && err.code === "limit_exceeded",
  );

  // 2. > 2,000 Central Directory entries cap.
  const tooMany = Array.from({ length: 2001 }, (_, i) => ({
    name: `f${i}.txt`,
    data: "",
    compressionMethod: 0,
  }));
  const tooManyZip = buildZip(tooMany);
  await assert.rejects(
    () => openZip(createArrayBufferReader(toArrayBuffer(tooManyZip))),
    (err: unknown) => err instanceof EpubError && err.code === "limit_exceeded",
  );

  // 3. Explicit zero-byte dir entries allowed; non-zero dir entries rejected.
  const goodDirZip = buildMinimalEpub([
    { name: "META-INF/", compressionMethod: 0 },
    { name: "META-INF/container.xml", data: containerXml("content.opf") },
    {
      name: "content.opf",
      data: `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/"><metadata><dc:title>Dir Test</dc:title><dc:language>en</dc:language></metadata><manifest><item id="c1" href="c1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c1"/></spine></package>`,
    },
    { name: "c1.xhtml", data: `<html><body><p>Hello world.</p></body></html>` },
  ]);
  const dirParsed = await parseEpub(createArrayBufferReader(toArrayBuffer(goodDirZip)));
  assert.equal(dirParsed.units?.length, 1);

  const badNonZeroDir = buildZip([
    { name: "OEBPS/", data: "bad", compressionMethod: 0 },
  ]);
  await assert.rejects(
    () => openZip(createArrayBufferReader(toArrayBuffer(badNonZeroDir))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // 4. Unix symlink rejected.
  const symlinkZip = buildZip([
    {
      name: "link",
      data: "/etc/passwd",
      versionMadeBy: (3 << 8) | 20,
      externalAttrs: 0o120777 << 16,
      compressionMethod: 0,
    },
  ]);
  await assert.rejects(
    () => openZip(createArrayBufferReader(toArrayBuffer(symlinkZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // 5. ZIP bit 0 encrypted flag, ZIP64 sentinel, LFH mismatch, unsupported method, bad UTF-8, path traversal, literal %.
  const flagZip = buildZip([{ name: "a.txt", data: "x", flags: 0x0001, compressionMethod: 0 }]);
  await assert.rejects(
    () => openZip(createArrayBufferReader(toArrayBuffer(flagZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  const zip64Cd = buildZip([
    { name: "a.txt", data: "x", compressionMethod: 0, overrideUncompressedSize: 0xffffffff },
  ]);
  await assert.rejects(
    () => openZip(createArrayBufferReader(toArrayBuffer(zip64Cd))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  const unsupportedZip = buildZip([{ name: "a.txt", data: "x", compressionMethod: 9 }]);
  const uz = await openZip(createArrayBufferReader(toArrayBuffer(unsupportedZip)));
  await assert.rejects(
    () => uz.readEntryText("a.txt", 1024),
    (err: unknown) => err instanceof EpubError && err.code === "unsupported_encoding",
  );

  // Spoofed EOCD bytes inside ZIP comment must not confuse genuine EOCD scan.
  const spoofComment = new Uint8Array([0x50, 0x4b, 0x05, 0x06, 0, 0, 0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]);
  const spoofZip = buildZip([{ name: "ok.txt", data: "good", compressionMethod: 0 }], {
    comment: spoofComment,
  });
  const openedSpoof = await openZip(createArrayBufferReader(toArrayBuffer(spoofZip)));
  assert.equal(await openedSpoof.readEntryText("ok.txt", 1024), "good");

  // Truncated CD record must throw EpubError("invalid_format"), never RangeError.
  const validZip = buildZip([{ name: "ok.txt", data: "good", compressionMethod: 0 }]);
  const eocdPos = validZip.byteLength - 22;
  const cdSizeView = new DataView(validZip.buffer, eocdPos + 12, 4);
  cdSizeView.setUint32(0, 10, true); // Shrink CD size < 46 bytes
  await assert.rejects(
    () => openZip(createArrayBufferReader(toArrayBuffer(validZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // Literal '%' in raw CD filename preserved; '../' relative OPF URI resolved cleanly.
  const pctZip = buildZip([{ name: "OEBPS/100%real.xhtml", data: "ok", compressionMethod: 0 }]);
  const pctOpened = await openZip(createArrayBufferReader(toArrayBuffer(pctZip)));
  assert.equal(await pctOpened.readEntryText("OEBPS/100%real.xhtml", 1024), "ok");
  assert.equal(resolveArchiveUri("OEBPS/toc/nav.xhtml", "../Text/ch1.xhtml#p1"), "OEBPS/Text/ch1.xhtml");
  assert.throws(
    () => resolveArchiveUri("ch1.xhtml", "../../escape.xhtml"),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // Bit-3 data descriptor supported seamlessly.
  const ddZip = buildZip([{ name: "dd.txt", data: "bit-3 ok", compressionMethod: 8, dataDescriptor: true }]);
  const ddOpened = await openZip(createArrayBufferReader(toArrayBuffer(ddZip)));
  assert.equal(await ddOpened.readEntryText("dd.txt", 1024), "bit-3 ok");
});

test("epub per-entry cap and cumulative 150 MiB deflate bomb abort cleanly", async () => {
  // Single spine file > 16 MiB aborts with limit_exceeded.
  const hugeChapter = "<p>" + "a ".repeat(8_500_000) + "</p>";
  const overEntryZip = buildMinimalEpub([
    { name: "META-INF/container.xml", data: containerXml("content.opf") },
    {
      name: "content.opf",
      data: `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/"><metadata><dc:title>Big</dc:title><dc:language>en</dc:language></metadata><manifest><item id="c1" href="c1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c1"/></spine></package>`,
    },
    { name: "c1.xhtml", data: `<html><body>${hugeChapter}</body></html>`, compressionMethod: 8 },
  ]);
  await assert.rejects(
    () => parseEpub(createArrayBufferReader(toArrayBuffer(overEntryZip)), { onUnit: async () => {} }),
    (err: unknown) => err instanceof EpubError && err.code === "limit_exceeded",
  );

  // 11 chapters of ~15.5 MiB compressed HTML trip cumulative 150 MiB decompression limit cleanly.
  const chBody = `<html><body><p>ok</p><div hidden>${"a".repeat(15_600_000)}</div></body></html>`; // ~15.6 MB
  const entries = [
    { name: "META-INF/container.xml", data: containerXml("content.opf") },
    {
      name: "content.opf",
      data: `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/"><metadata><dc:title>Bomb</dc:title><dc:language>en</dc:language></metadata><manifest>${Array.from({ length: 11 }, (_, i) => `<item id="c${i}" href="c${i}.xhtml" media-type="application/xhtml+xml"/>`).join("")}</manifest><spine>${Array.from({ length: 11 }, (_, i) => `<itemref idref="c${i}"/>`).join("")}</spine></package>`,
    },
    ...Array.from({ length: 11 }, (_, i) => ({
      name: `c${i}.xhtml`,
      data: chBody,
      compressionMethod: 8,
    })),
  ];
  const bombZip = buildMinimalEpub(entries);
  assert.ok(bombZip.byteLength < 1_000_000, "test zip itself stays small");
  await assert.rejects(
    () => parseEpub(createArrayBufferReader(toArrayBuffer(bombZip)), { onUnit: async () => {} }),
    (err: unknown) => err instanceof EpubError && err.code === "limit_exceeded",
  );
});

test("epub META-INF/encryption.xml strict XML, DRM rejection vs font obfuscation", async () => {
  const baseBook = (encXml: string) =>
    buildMinimalEpub([
      { name: "META-INF/container.xml", data: containerXml("content.opf") },
      { name: "META-INF/encryption.xml", data: encXml },
      {
        name: "content.opf",
        data: `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/"><metadata><dc:title>Enc</dc:title><dc:language>en</dc:language></metadata><manifest><item id="c1" href="text/c1.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c1"/></spine></package>`,
      },
      { name: "text/c1.xhtml", data: `<html><body><p>Playable.</p></body></html>` },
    ]);

  // Allowed IDPF font obfuscation on non-spine font file passes.
  const okFontZip = baseBook(
    `<encryption xmlns="urn:oasis:names:tc:opendocument:xmlns:container" xmlns:enc="http://www.w3.org/2001/04/xmlenc#"><enc:EncryptedData><enc:EncryptionMethod Algorithm="http://www.idpf.org/2008/embedding"/><enc:CipherData><enc:CipherReference URI="fonts/a.otf"/></enc:CipherData></enc:EncryptedData></encryption>`,
  );
  const okRes = await parseEpub(createArrayBufferReader(toArrayBuffer(okFontZip)));
  assert.equal(okRes.units?.length, 1);

  // Encrypted spine file rejected even with font obfuscation algorithm.
  const encSpineZip = baseBook(
    `<encryption><EncryptedData><EncryptionMethod Algorithm="http://www.idpf.org/2008/embedding"/><CipherData><CipherReference URI="text/c1.xhtml"/></CipherData></EncryptedData></encryption>`,
  );
  await assert.rejects(
    () => parseEpub(createArrayBufferReader(toArrayBuffer(encSpineZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // DRM AES algorithm rejected even on non-spine file.
  const aesZip = baseBook(
    `<encryption><EncryptedData><EncryptionMethod Algorithm="http://www.w3.org/2001/04/xmlenc#aes128-cbc"/><CipherData><CipherReference URI="fonts/a.otf"/></CipherData></EncryptedData></encryption>`,
  );
  await assert.rejects(
    () => parseEpub(createArrayBufferReader(toArrayBuffer(aesZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // Truncated/unbalanced XML fails closed.
  const badXmlZip = baseBook(`<encryption><EncryptedData></encryption>`);
  await assert.rejects(
    () => parseEpub(createArrayBufferReader(toArrayBuffer(badXmlZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );

  // Duplicate EncryptionMethod fails closed.
  const multiMethodZip = baseBook(
    `<encryption><EncryptedData><EncryptionMethod Algorithm="http://www.idpf.org/2008/embedding"/><EncryptionMethod Algorithm="http://www.w3.org/2001/04/xmlenc#aes128-cbc"/><CipherData><CipherReference URI="fonts/a.otf"/></CipherData></EncryptedData></encryption>`,
  );
  await assert.rejects(
    () => parseEpub(createArrayBufferReader(toArrayBuffer(multiMethodZip))),
    (err: unknown) => err instanceof EpubError && err.code === "invalid_format",
  );
});

test("epub OPF metadata, ToC deduplication/reconciliation, XHTML semantics & 900 KiB splitting", async () => {
  // Large chapter generating > 900 KiB JSON to test split + TOC reconciliation + self-closing tags + hidden nesting.
  const longPara = "Sentence one for testing! ".repeat(20_000); // ~520 KB
  const epub = buildMinimalEpub([
    { name: "META-INF/container.xml", data: containerXml("EPUB/content.opf") },
    {
      name: "EPUB/content.opf",
      data: `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0">
  <metadata>
    <dc:title id="full">Ignored Subtitle Combo</dc:title>
    <dc:title id="main">Main Title</dc:title>
    <meta refines="#main" property="title-type">main</meta>
    <dc:creator>Author One</dc:creator>
    <dc:creator>Author Two</dc:creator>
    <dc:language>invalid_tag</dc:language>
  </metadata>
  <manifest>
    <item id="nav" href="toc.xhtml" media-type="application/xhtml+xml" properties="nav"/>
    <item id="cover" href="cover.xhtml" media-type="application/xhtml+xml"/>
    <item id="ch1" href="ch1.xhtml" media-type="application/xhtml+xml"/>
    <item id="notes" href="notes.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine>
    <itemref idref="nav"/>
    <itemref idref="cover"/>
    <itemref idref="ch1"/>
    <itemref idref="ch1"/>
    <itemref idref="notes" linear="no"/>
  </spine>
</package>`,
    },
    {
      name: "EPUB/toc.xhtml",
      data: `<?xml version="1.0" encoding="utf-8"?>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">
<head><title>Contents</title></head>
<body>
  <nav epub:type="toc">
    <ol>
      <li><a href="cover.xhtml">Cover</a></li>
      <li><a href="ch1.xhtml#s1">Chapter One</a></li>
      <li><a href="ch1.xhtml#s2">Chapter One Section Two</a></li>
      <li><a href="https://example.org/ext">External Link</a></li>
      <li><a href="#local">Hash Only</a></li>
    </ol>
  </nav>
</body>
</html>`,
    },
    {
      name: "EPUB/cover.xhtml",
      data: `<html><body><p><img src="cover.jpg"/></p></body></html>`,
    },
    {
      name: "EPUB/ch1.xhtml",
      data: `<?xml version="1.0" encoding="utf-8"?>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">
<head><title/> </head>
<body>
  <script/>
  <style/>
  <svg/>
  <h1>Chapter 1 Heading</h1>
  <div hidden><div>Secret nested</div> Still secret</div>
  <p>Visible line with footnote.<a epub:type="noteref" href="#f1"><sup>1</sup></a></p>
  <p class="asterism">* * *</p>
  <section epub:type="z3998:poem"><p>Roses are red,<br/><span>Violets are blue.</span></p></section>
  <table><tr><th>PT</th><td><p>EN</p></td></tr></table>
  <ul><li><p>List Para</p></li><li>Plain Item</li></ul>
  <div>Leaf Div</div>
  <p>${longPara}</p>
  <p>${longPara}</p>
</body>
</html>`,
    },
    {
      name: "EPUB/notes.xhtml",
      data: `<html><body><p>Endnote text.</p></body></html>`,
    },
  ]);

  const blob = new Blob([toArrayBuffer(epub)], { type: "application/epub+zip" });
  const parsed = await parseEpub(createBlobReader(blob), { languageHint: "fr-CA" });

  assert.equal(parsed.title, "Main Title");
  assert.deepEqual(parsed.creators, ["Author One", "Author Two"]);
  assert.equal(parsed.language, "fr-CA");
  assert.ok(parsed.units && parsed.units.length >= 3); // ch1 split into >=2 parts + notes

  const ch1Part1 = parsed.units[0];
  assert.equal(ch1Part1.partIndex, 1);
  assert.ok((ch1Part1.partCount ?? 0) >= 2);
  assert.equal(ch1Part1.title, `Chapter One (Part 1/${ch1Part1.partCount})`);
  assert.equal(ch1Part1.role, "bodymatter");

  const serializedText = JSON.stringify(ch1Part1.blocks);
  assert.ok(!serializedText.includes("Secret nested"));
  assert.ok(!serializedText.includes("Still secret"));
  assert.ok(!serializedText.includes("footnote.1"));
  assert.ok(serializedText.includes("Visible line with footnote."));
  assert.ok(serializedText.includes("PT — EN"));
  assert.ok(serializedText.includes("List Para"));
  assert.ok(serializedText.includes("Plain Item"));
  assert.ok(serializedText.includes("Leaf Div"));
  assert.ok(ch1Part1.blocks.some((b) => b.kind === "poetry" && b.lines.length === 2));
  assert.ok(ch1Part1.blocks.some((b) => b.kind === "divider"));

  for (const u of parsed.units) {
    assert.ok(Buffer.byteLength(JSON.stringify(u), "utf8") <= 1_048_576);
  }

  const last = parsed.units[parsed.units.length - 1];
  assert.equal(last.role, "backmatter");

  // Reconciled tocTree omits nav.xhtml & cover.xhtml and expands split ch1 parts.
  const titles = parsed.tocTree.map((n: EpubTocNode) => n.title);
  assert.ok(!titles.includes("Cover"));
  assert.ok(titles.some((t) => t.startsWith("Chapter One (Part 1/")));
  assert.ok(titles.includes("notes"));
});

test("epub properties=nav with non-nav readable content strips nav and assigns frontmatter", async () => {
  const epub = buildMinimalEpub([
    { name: "META-INF/container.xml", data: containerXml("content.opf") },
    {
      name: "content.opf",
      data: `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0"><metadata><dc:title>Nav Content</dc:title><dc:language>en</dc:language></metadata><manifest><item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/></manifest><spine><itemref idref="nav"/></spine></package>`,
    },
    {
      name: "nav.xhtml",
      data: `<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops"><body><nav epub:type="toc"><ol><li><a href="nav.xhtml">Intro</a></li></ol></nav><p>Readable foreword text.</p></body></html>`,
    },
  ]);
  const res = await parseEpub(createArrayBufferReader(toArrayBuffer(epub)));
  assert.equal(res.units?.length, 1);
  assert.equal(res.units[0].role, "frontmatter");
  assert.deepEqual(res.units[0].blocks, [{ kind: "prose", runs: [{ kind: "text", text: "Readable foreword text." }] }]);
});

test("epub parses committed sample EPUBs and any present ephemeral EPUBs", async () => {
  const repoRoot = path.resolve(import.meta.dirname, "../../..");

  const usherBytes = readFileSync(path.join(repoRoot, "samples/fall_of_the_house_of_usher_pg932.epub"));
  const usher = await parseEpub(createArrayBufferReader(toArrayBuffer(usherBytes)));
  assert.equal(usher.title, "The Fall of the House of Usher");
  assert.equal(usher.units?.length, 3);
  assert.equal(usher.units[0].role, "frontmatter");
  assert.equal(usher.units[0].title, "Project Gutenberg Header");
  assert.equal(usher.units[1].role, "bodymatter");
  assert.equal(usher.units[1].title, "THE FALL OF THE HOUSE OF USHER");
  const usherBodyJson = JSON.stringify(usher.units[1].blocks);
  assert.ok(usherBodyJson.includes("DURING the whole of a dull"));
  assert.ok(!usherBodyJson.includes("THE FULL PROJECT GUTENBERG"));
  assert.equal(usher.units[2].role, "backmatter");
  assert.equal(usher.units[2].title, "Project Gutenberg License");

  const metaBytes = readFileSync(path.join(repoRoot, "samples/metamorphosis_pg5200.epub"));
  const meta = await parseEpub(createArrayBufferReader(toArrayBuffer(metaBytes)));
  assert.equal(meta.title, "Metamorphosis");
  assert.ok(meta.units && meta.units.length === 6);
  assert.equal(meta.units[0].role, "frontmatter"); // PG Header
  assert.equal(meta.units[1].role, "frontmatter"); // Leading heading-only titlepage
  assert.equal(meta.units[2].role, "bodymatter");
  assert.equal(meta.units[2].title, "I");
  assert.ok(JSON.stringify(meta.units[2].blocks).includes("One morning, when Gregor Samsa"));
  assert.equal(meta.units[3].role, "bodymatter");
  assert.equal(meta.units[3].title, "II");
  assert.equal(meta.units[4].role, "bodymatter");
  assert.equal(meta.units[4].title, "III");
  assert.ok(!JSON.stringify(meta.units[4].blocks).includes("THE FULL PROJECT GUTENBERG"));
  assert.equal(meta.units[5].role, "backmatter");
  assert.equal(meta.units[5].title, "Project Gutenberg License");

  const minimalPath = path.join(repoRoot, "docs/ephemeral/minimal.epub");
  if (existsSync(minimalPath)) {
    const minBytes = readFileSync(minimalPath);
    const minimal = await parseEpub(createArrayBufferReader(toArrayBuffer(minBytes)));
    assert.equal(minimal.title, "Sample .epub Book");
    assert.equal(minimal.units?.length, 3); // toc.xhtml skipped; chapter_1, chapter_2, copyright
  }

  const rubaiyatPath = path.join(
    repoRoot,
    "docs/ephemeral/omar-khayyam_the-rubaiyat-of-omar-khayyam_edward-fitzgerald.epub",
  );
  if (existsSync(rubaiyatPath)) {
    const rubBytes = readFileSync(rubaiyatPath);
    const rub = await parseEpub(createArrayBufferReader(toArrayBuffer(rubBytes)));
    assert.equal(rub.title, "The Rubáiyát of Omar Khayyám");
    assert.ok(rub.units?.some((u) => u.blocks.some((b) => b.kind === "poetry")));
  }

  const spokePath = path.join(
    repoRoot,
    "docs/ephemeral/pedro-carolino-jose-da-fonseca_english-as-she-is-spoke.epub",
  );
  if (existsSync(spokePath)) {
    const spokeBytes = readFileSync(spokePath);
    const spoke = await parseEpub(createArrayBufferReader(toArrayBuffer(spokeBytes)));
    assert.equal(spoke.title, "English as She Is Spoke");
    assert.deepEqual(spoke.creators, ["Pedro Carolino", "José da Fonseca"]);
    assert.equal(spoke.language, "en-GB");
  }
});

test("epub in-band Project Gutenberg text markers split boilerplate without pg-header/pg-footer divs", async () => {
  const epub = buildMinimalEpub([
    { name: "META-INF/container.xml", data: containerXml("content.opf") },
    {
      name: "content.opf",
      data: `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/"><metadata><dc:title>Inband PG</dc:title><dc:language>en</dc:language></metadata><manifest><item id="c1" href="story.html" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c1"/></spine></package>`,
    },
    {
      name: "story.html",
      data: `<html><body>
        <p>The Project Gutenberg EBook of Demo</p>
        <p>*** START OF THIS PROJECT GUTENBERG EBOOK DEMO ***</p>
        <p>Once upon a time.</p>
        <p>*** END OF THIS PROJECT GUTENBERG EBOOK DEMO ***</p>
        <p>End of the Project Gutenberg License.</p>
      </body></html>`,
    },
  ]);

  const parsed = await parseEpub(createArrayBufferReader(toArrayBuffer(epub)));
  assert.equal(parsed.units?.length, 3);
  assert.equal(parsed.units[0].role, "frontmatter");
  assert.equal(parsed.units[0].title, "Project Gutenberg Header");
  assert.equal(parsed.units[1].role, "bodymatter");
  assert.ok(JSON.stringify(parsed.units[1].blocks).includes("Once upon a time."));
  assert.ok(!JSON.stringify(parsed.units[1].blocks).includes("START OF THIS"));
  assert.ok(!JSON.stringify(parsed.units[1].blocks).includes("END OF THIS"));
  assert.equal(parsed.units[2].role, "backmatter");
  assert.equal(parsed.units[2].title, "Project Gutenberg License");
  assert.notEqual(parsed.units[0].unitSlug, parsed.units[1].unitSlug);
  assert.notEqual(parsed.units[1].unitSlug, parsed.units[2].unitSlug);
});
