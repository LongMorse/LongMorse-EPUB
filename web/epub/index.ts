import { parseContainerXml, parseOpfXml } from "./package.js";
import {
  type RawTocEntry,
  buildNavigationFromOpf,
  parseNavXhtml,
  parseNcxXml,
  pruneEmptyGroups,
} from "./toc.js";
import {
  EpubError,
  type EpubParseOptions,
  type EpubParseResult,
  type EpubRole,
  type EpubTocNode,
  type EpubUnit,
  MAX_CONTAINER_XML_BYTES,
  MAX_EMITTED_UNITS,
  MAX_METADATA_CODE_POINTS,
  MAX_OPF_BYTES,
  MAX_TOC_BYTES,
  type RandomAccessReader,
  WarningCollector,
  normalizeSlug,
  throwIfCancelled,
  truncateCodePoints,
} from "./types.js";
import { extractSpineXhtml, partitionSpineIntoUnits } from "./xhtml.js";
import { openZip, parseEncryptionXml } from "./zip.js";

export * from "./types.js";
export {
  createArrayBufferReader,
  createBlobReader,
  normalizeArchivePath,
  openZip,
  parseEncryptionXml,
  resolveArchiveUri,
} from "./zip.js";

interface EmittedUnitSummary {
  unitSlug: string;
  spineIndex: number;
  partIndex?: number;
  partCount?: number;
  title: string;
  role: EpubRole;
  language: string;
  byteSizeEstimate: number;
}

function stemWithoutEpub(fileName: string | undefined): string {
  if (!fileName) return "";
  const stripped = fileName.replace(/\.epub$/i, "").trim();
  return truncateCodePoints(stripped, MAX_METADATA_CODE_POINTS);
}

function slugFromFilePath(path: string): string {
  const base = path.split("/").pop() ?? path;
  const stem = base.replace(/\.(xhtml|html|htm)$/i, "");
  return normalizeSlug(stem, "section");
}

function stemTitleFromPath(path: string): string {
  const base = path.split("/").pop() ?? path;
  return truncateCodePoints(
    base.replace(/\.(xhtml|html|htm)$/i, "") || "Section",
    MAX_METADATA_CODE_POINTS,
  );
}

/**
 * Reconciles raw ToC nodes against actual emitted units per `spineIndex`:
 * - drops skipped/non-playable spine files
 * - expands split chapters (`partCount > 1`) into sibling unit nodes
 * - propagates resolved `role`, `language`, `title`, and `byteSizeEstimate`
 * - prunes empty groups iteratively
 */
function reconcileTocTree(
  rawTree: EpubTocNode[],
  emittedBySpineIndex: Map<number, EmittedUnitSummary[]>,
): EpubTocNode[] {
  interface StackFrame {
    src: EpubTocNode[];
    idx: number;
    dst: EpubTocNode[];
  }
  const reconciledRoot: EpubTocNode[] = [];
  const stack: StackFrame[] = [{ src: rawTree, idx: 0, dst: reconciledRoot }];

  while (stack.length > 0) {
    const frame = stack[stack.length - 1];
    if (frame.idx >= frame.src.length) {
      stack.pop();
      continue;
    }
    const node = frame.src[frame.idx];
    frame.idx += 1;

    if (node.kind === "group") {
      const dstChildren: EpubTocNode[] = [];
      frame.dst.push({
        id: node.id,
        kind: "group",
        title: node.title,
        children: dstChildren,
      });
      if (node.children && node.children.length > 0) {
        stack.push({ src: node.children, idx: 0, dst: dstChildren });
      }
      continue;
    }

    if (node.spineIndex === undefined) continue;
    const summaries = emittedBySpineIndex.get(node.spineIndex);
    if (!summaries || summaries.length === 0) {
      continue;
    }

    for (let i = 0; i < summaries.length; i += 1) {
      const s = summaries[i];
      const suffix =
        s.partCount && s.partCount > 1
          ? `-p-${s.partIndex}`
          : summaries.length > 1
            ? `-s-${i + 1}`
            : "";
      frame.dst.push({
        id: `${node.id}${suffix}`,
        kind: "unit",
        title: s.title,
        role: s.role,
        unitSlug: s.unitSlug,
        spineIndex: s.spineIndex,
        ...(s.partIndex !== undefined ? { partIndex: s.partIndex } : {}),
        ...(s.partCount !== undefined ? { partCount: s.partCount } : {}),
        language: s.language,
        byteSizeEstimate: s.byteSizeEstimate,
      });
    }
  }

  return pruneEmptyGroups(reconciledRoot);
}

/**
 * Parses an EPUB archive into semantic text units and reconciled navigation hierarchy.
 * Streams units via `options.onUnit` without retaining unit payloads when `onUnit` is supplied.
 */
export async function parseEpub(
  reader: RandomAccessReader,
  options: EpubParseOptions = {},
): Promise<EpubParseResult> {
  const cancelOpts = { signal: options.signal, isCancelled: options.isCancelled };
  const warnings = new WarningCollector();

  const zip = await openZip(reader, cancelOpts);

  // Stage 1: parse META-INF/encryption.xml & check container.xml before reading container.xml.
  const encryptedPaths = await parseEncryptionXml(zip, cancelOpts);
  if (encryptedPaths.has("META-INF/container.xml")) {
    throw new EpubError("invalid_format", "Encrypted container.xml is not supported.");
  }

  const containerXml = await zip.readEntryText(
    "META-INF/container.xml",
    MAX_CONTAINER_XML_BYTES,
    cancelOpts,
  );
  const opfPath = parseContainerXml(containerXml);

  // Stage 2: check resolved OPF path before reading OPF.
  if (encryptedPaths.has(opfPath)) {
    throw new EpubError("invalid_format", "Encrypted OPF package document is not supported.");
  }
  const opfXml = await zip.readEntryText(opfPath, MAX_OPF_BYTES, cancelOpts);
  const opf = parseOpfXml(opfXml, opfPath, warnings, options.languageHint);

  if (opf.navPath && encryptedPaths.has(opf.navPath)) {
    throw new EpubError("invalid_format", "Encrypted EPUB navigation document is not supported.");
  }
  if (opf.ncxPath && encryptedPaths.has(opf.ncxPath)) {
    throw new EpubError("invalid_format", "Encrypted EPUB NCX document is not supported.");
  }
  for (const s of opf.spine) {
    if (encryptedPaths.has(s.path)) {
      throw new EpubError("invalid_format", `Encrypted spine document: ${s.path}`);
    }
  }

  // Navigation parsing: EPUB 3 nav.xhtml primary, EPUB 2 toc.ncx fallback.
  let rawNav: {
    entries: RawTocEntry[];
    basePath: string;
    landmarkRoles?: Map<string, EpubRole>;
  } | null = null;

  if (opf.navPath && zip.getEntry(opf.navPath)) {
    const navHtml = await zip.readEntryText(opf.navPath, MAX_TOC_BYTES, cancelOpts);
    const parsedNav = parseNavXhtml(navHtml, opf.navPath);
    if (parsedNav.entries.length > 0 || parsedNav.landmarkRoles.size > 0) {
      rawNav = {
        entries: parsedNav.entries,
        basePath: opf.navPath,
        landmarkRoles: parsedNav.landmarkRoles,
      };
    }
  }

  if ((!rawNav || rawNav.entries.length === 0) && opf.ncxPath && zip.getEntry(opf.ncxPath)) {
    const ncxXml = await zip.readEntryText(opf.ncxPath, MAX_TOC_BYTES, cancelOpts);
    const ncxEntries = parseNcxXml(ncxXml);
    if (ncxEntries.length > 0) {
      rawNav = {
        entries: ncxEntries,
        basePath: opf.ncxPath,
        landmarkRoles: rawNav?.landmarkRoles,
      };
    }
  }

  const nav = buildNavigationFromOpf(opf, rawNav, warnings);
  const collectedUnits: EpubUnit[] | undefined = options.onUnit ? undefined : [];
  const emittedBySpineIndex = new Map<number, EmittedUnitSummary[]>();
  let totalEmittedUnits = 0;

  // Order spine extraction matching buildNavigationFromOpf (linear items, then linear="no").
  const orderedSpine = [
    ...opf.spine.filter((s) => s.linear),
    ...opf.spine.filter((s) => !s.linear),
  ];

  let seenBodymatterProse = false;

  for (const entry of orderedSpine) {
    throwIfCancelled(cancelOpts);
    if (!zip.getEntry(entry.path)) {
      warnings.add(`Skipped missing spine entry: ${entry.path}`);
      continue;
    }

    const extracted = await extractSpineXhtml(zip, entry.path, {
      linear: entry.linear,
      isNavDocument: entry.isNav,
      landmarkRole: nav.landmarkRolesByPath.get(entry.path),
      signal: options.signal,
      isCancelled: options.isCancelled,
    });

    if (!extracted.playable) {
      if (!extracted.strippedNavOnly) {
        warnings.add(`Skipped non-playable spine entry: ${entry.path}`);
      }
      continue;
    }

    const fileTitle =
      nav.tocTitlesBySpineIndex.get(entry.spineIndex) ||
      extracted.firstHeading ||
      extracted.headTitle ||
      stemTitleFromPath(entry.path);
    const fileSlug = slugFromFilePath(entry.path);

    const summaries: EmittedUnitSummary[] = [];
    for (const section of extracted.sections) {
      let effectiveRole = section.role;
      if (
        !section.hasExplicitRole &&
        section.role === "bodymatter" &&
        !section.hasProseOrPoetry &&
        !seenBodymatterProse
      ) {
        effectiveRole = "frontmatter";
      } else if (effectiveRole === "bodymatter" && section.hasProseOrPoetry) {
        seenBodymatterProse = true;
      }

      const unitWarnings = new WarningCollector();
      if (totalEmittedUnits === 0) {
        for (const w of warnings.toArray()) {
          unitWarnings.add(w);
        }
      }

      const baseSlug = section.slugOverride
        ? `${fileSlug.slice(0, 50)}-${section.slugOverride}`
        : fileSlug;
      const baseTitle = section.titleOverride || fileTitle;

      const units = partitionSpineIntoUnits({
        spineIndex: entry.spineIndex,
        baseSlug,
        baseTitle,
        role: effectiveRole,
        language: opf.language,
        blocks: section.blocks,
        warnings: unitWarnings,
        targetUnitBytes: options.targetUnitBytes,
        maxUnitBytes: options.maxUnitBytes,
        measureUnitBytes: options.measureUnitBytes,
      });

      for (const unit of units) {
        throwIfCancelled(cancelOpts);
        totalEmittedUnits += 1;
        if (totalEmittedUnits > MAX_EMITTED_UNITS) {
          throw new EpubError("limit_exceeded", "EPUB exceeds 5,000 emitted units limit.");
        }
        if (options.onUnit) {
          await options.onUnit(unit);
        } else if (collectedUnits) {
          collectedUnits.push(unit);
        }
        summaries.push({
          unitSlug: unit.unitSlug,
          spineIndex: unit.spineIndex,
          partIndex: unit.partIndex,
          partCount: unit.partCount,
          title: unit.title,
          role: unit.role,
          language: unit.language,
          byteSizeEstimate: unit.byteSizeEstimate,
        });
      }
    }
    emittedBySpineIndex.set(entry.spineIndex, summaries);
  }

  if (totalEmittedUnits === 0) {
    throw new EpubError("invalid_format", "EPUB contains no readable text content.");
  }

  const tocTree = reconcileTocTree(nav.tocTree, emittedBySpineIndex);
  const bookTitle = opf.title || stemWithoutEpub(options.fileNameHint) || "EPUB Book";

  return {
    title: bookTitle,
    creators: opf.creators,
    language: opf.language,
    tocTree,
    warnings: warnings.toArray(),
    ...(collectedUnits ? { units: collectedUnits } : {}),
  };
}
