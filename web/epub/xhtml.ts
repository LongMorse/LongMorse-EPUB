import { Parser } from "htmlparser2";
import {
  DEFAULT_MAX_UNIT_BYTES,
  DEFAULT_TARGET_UNIT_BYTES,
  type EpubBlock,
  EpubError,
  type EpubRole,
  type EpubRun,
  type EpubUnit,
  MAX_METADATA_CODE_POINTS,
  MAX_SPINE_XHTML_BYTES,
  type WarningCollector,
  normalizeSlug,
  truncateCodePoints,
} from "./types.js";
import { roleFromTokens } from "./toc.js";
import type { ZipArchive } from "./zip.js";

const MAX_ELEMENT_DEPTH = 512;
const DIVIDER_CLASS_RE = /\b(?:asterism|break|scene-break|separator)\b/i;
const DIVIDER_TEXT_RE = /^(?:\*\s*\*\s*\*|[*❧⁂—]{1,5})$/;
const INLINE_CONTAINER_TAGS = new Set<string>([
  "p",
  "blockquote",
  "li",
  "dt",
  "dd",
  "div",
]);
const BLOCK_BOUNDARY_TAGS = new Set<string>([
  "p",
  "h1",
  "h2",
  "h3",
  "h4",
  "h5",
  "h6",
  "hr",
  "blockquote",
  "li",
  "dt",
  "dd",
  "div",
  "ul",
  "ol",
  "dl",
  "table",
  "section",
  "article",
  "header",
  "footer",
  "aside",
  "figure",
  "figcaption",
  "pre",
  "nav",
]);
const SKIP_SUBTREE_TAGS = new Set<string>([
  "style",
  "script",
  "noscript",
  "template",
  "img",
  "svg",
  "audio",
  "video",
  "canvas",
  "iframe",
  "object",
]);

const textEncoder = new TextEncoder();

function utf8Bytes(str: string): number {
  return textEncoder.encode(str).byteLength;
}

function getAttrIgnoreNs(attrs: Record<string, string>, localName: string): string | undefined {
  if (attrs[localName] !== undefined) return attrs[localName];
  const suffix = `:${localName}`;
  for (const [k, v] of Object.entries(attrs)) {
    const lower = k.toLowerCase();
    if (lower === localName || lower.endsWith(suffix)) {
      return v;
    }
  }
  return undefined;
}

function hasTypeToken(rawAttr: string | undefined, targetToken: string): boolean {
  if (!rawAttr) return false;
  const want = targetToken.toLowerCase();
  for (const rawTok of rawAttr.split(/\s+/)) {
    const tok = rawTok.trim().toLowerCase();
    if (!tok) continue;
    if (tok === want) return true;
  }
  return false;
}

function collapseText(raw: string): string {
  return raw.replace(/\s+/g, " ").trim();
}

const PG_START_MARKER_RE =
  /^\*{3}\s*(?:START|BEGINNING)\s+OF\s+(?:THE|THIS)\s+PROJECT\s+GUTENBERG\b/i;
const PG_END_MARKER_RE =
  /^\*{3}\s*END\s+OF\s+(?:THE|THIS)\s+PROJECT\s+GUTENBERG\b/i;

export interface ExtractedSection {
  slugOverride?: string;
  titleOverride?: string;
  role: EpubRole;
  hasExplicitRole: boolean;
  hasProseOrPoetry: boolean;
  blocks: EpubBlock[];
}

export interface ExtractedSpineContent {
  playable: boolean;
  sections: ExtractedSection[];
  headTitle?: string;
  firstHeading?: string;
  strippedNavOnly: boolean;
}

function isPlayableBlocks(blocks: readonly EpubBlock[]): boolean {
  return blocks.some(
    (b) => b.kind === "prose" || b.kind === "poetry" || b.kind === "heading",
  );
}

function blockPlainText(block: EpubBlock): string {
  if (block.kind === "divider") return "";
  if (block.kind === "poetry") {
    return block.lines.map((l) => l.map((r) => r.text).join("")).join(" ");
  }
  return block.runs.map((r) => r.text).join("");
}

/**
 * Streams and extracts semantic blocks from a single EPUB XHTML/HTML spine document.
 */
export async function extractSpineXhtml(
  zip: ZipArchive,
  path: string,
  options: {
    linear: boolean;
    isNavDocument: boolean;
    landmarkRole?: EpubRole;
    signal?: AbortSignal;
    isCancelled?: () => boolean;
  },
): Promise<ExtractedSpineContent> {
  const bodyBlocks: EpubBlock[] = [];
  const pgHeaderBlocks: EpubBlock[] = [];
  const pgFooterBlocks: EpubBlock[] = [];
  let elementDepth = 0;

  // Depth markers (0 = inactive, > 0 = depth at which mode was entered).
  let headStartDepth = 0;
  let headTitleStartDepth = 0;
  let bodyStartDepth = 0;
  let skipStartDepth = 0;
  let hiddenStartDepth = 0;
  let noterefStartDepth = 0;
  let navStripStartDepth = 0;
  let poemStartDepth = 0;
  let pgHeaderStartDepth = 0;
  let pgFooterStartDepth = 0;

  let headTitleBuf = "";
  let capturedHeadTitle: string | undefined;
  let firstHeading: string | undefined;
  let bodyRole: EpubRole | undefined;
  let topSectionCount = 0;
  let firstSectionRole: EpubRole | undefined;
  let sawAnyNavStripped = false;

  const pushBlock = (blk: EpubBlock): void => {
    if (pgHeaderStartDepth > 0) {
      pgHeaderBlocks.push(blk);
    } else if (pgFooterStartDepth > 0) {
      pgFooterBlocks.push(blk);
    } else {
      bodyBlocks.push(blk);
    }
  };

  interface BlockFrame {
    depth: number;
    tag: string;
    classAttr: string;
    text: string;
    hadStrippedMedia: boolean;
  }
  const blockStack: BlockFrame[] = [];

  let headingCapture: {
    depth: number;
    level: 1 | 2 | 3 | 4 | 5 | 6;
    text: string;
  } | null = null;

  let poetryCapture: {
    depth: number;
    lines: string[];
    currentLine: string;
  } | null = null;

  let tableState: {
    tableDepth: number;
    rowDepth: number;
    cellDepth: number;
    cells: string[];
    cellText: string;
  } | null = null;

  const isSuppressed = (): boolean =>
    headStartDepth > 0 ||
    skipStartDepth > 0 ||
    hiddenStartDepth > 0 ||
    noterefStartDepth > 0 ||
    navStripStartDepth > 0;

  const flushTopInlineFrame = (): void => {
    const top = blockStack[blockStack.length - 1];
    if (!top) return;
    const clean = collapseText(top.text);
    top.text = "";
    if (!clean) return;
    if (top.tag === "p" && !top.hadStrippedMedia) {
      if (DIVIDER_CLASS_RE.test(top.classAttr) || DIVIDER_TEXT_RE.test(clean)) {
        pushBlock({ kind: "divider" });
        return;
      }
    }
    pushBlock({ kind: "prose", runs: [{ kind: "text", text: clean }] });
  };

  const emitDivider = (): void => {
    flushTopInlineFrame();
    pushBlock({ kind: "divider" });
  };

  const parser = new Parser(
    {
      onopentag(rawName, attrs) {
        elementDepth += 1;
        if (elementDepth > MAX_ELEMENT_DEPTH) {
          return;
        }
        const name = rawName.toLowerCase();

        if (headStartDepth === 0 && name === "head") {
          headStartDepth = elementDepth;
          return;
        }
        if (headStartDepth > 0) {
          if (name === "title" && headTitleStartDepth === 0 && !capturedHeadTitle) {
            headTitleStartDepth = elementDepth;
            headTitleBuf = "";
          }
          return;
        }

        if (name === "body" && bodyStartDepth === 0) {
          bodyStartDepth = elementDepth;
          bodyRole = roleFromTokens(getAttrIgnoreNs(attrs, "type"));
          return;
        }
        if (bodyStartDepth === 0) return;

        // Track generic-element suppression/mode start depths safely.
        if (skipStartDepth === 0 && SKIP_SUBTREE_TAGS.has(name)) {
          skipStartDepth = elementDepth;
          const top = blockStack[blockStack.length - 1];
          if (top && (name === "img" || name === "svg")) {
            top.hadStrippedMedia = true;
          }
          return;
        }

        const isHidden =
          attrs.hidden !== undefined ||
          (attrs["aria-hidden"] ?? "").trim().toLowerCase() === "true";
        if (hiddenStartDepth === 0 && isHidden) {
          hiddenStartDepth = elementDepth;
          return;
        }

        const epubType = getAttrIgnoreNs(attrs, "type");
        const roleAttr = (attrs.role ?? "").trim().toLowerCase();

        if (
          navStripStartDepth === 0 &&
          options.isNavDocument &&
          name === "nav" &&
          (hasTypeToken(epubType, "toc") ||
            hasTypeToken(epubType, "landmarks") ||
            hasTypeToken(epubType, "page-list") ||
            roleAttr === "doc-toc")
        ) {
          navStripStartDepth = elementDepth;
          sawAnyNavStripped = true;
          return;
        }

        if (
          noterefStartDepth === 0 &&
          (hasTypeToken(epubType, "noteref") || roleAttr === "doc-noteref")
        ) {
          noterefStartDepth = elementDepth;
          const top = blockStack[blockStack.length - 1];
          if (top) top.hadStrippedMedia = true;
          return;
        }

        if (isSuppressed()) return;

        const elemId = (attrs.id ?? "").trim().toLowerCase();
        const isPgBoilerplate = hasTypeToken(attrs.class, "pg-boilerplate");
        const isPgHeaderContainer =
          (name === "div" || name === "section") &&
          pgHeaderStartDepth === 0 &&
          pgFooterStartDepth === 0 &&
          (elemId === "pg-header" ||
            (isPgBoilerplate && hasTypeToken(attrs.class, "header")));
        const isPgFooterContainer =
          (name === "div" || name === "section") &&
          pgHeaderStartDepth === 0 &&
          pgFooterStartDepth === 0 &&
          (elemId === "pg-footer" ||
            (isPgBoilerplate && hasTypeToken(attrs.class, "footer")));

        if (isPgHeaderContainer || isPgFooterContainer) {
          flushTopInlineFrame();
          if (isPgHeaderContainer) {
            pgHeaderStartDepth = elementDepth;
          } else {
            pgFooterStartDepth = elementDepth;
          }
          blockStack.push({
            depth: elementDepth,
            tag: name,
            classAttr: attrs.class ?? "",
            text: "",
            hadStrippedMedia: false,
          });
          return;
        }

        if (elementDepth === bodyStartDepth + 1 && name === "section") {
          topSectionCount += 1;
          if (topSectionCount === 1) {
            firstSectionRole = roleFromTokens(epubType);
          }
        }

        if (
          poemStartDepth === 0 &&
          (hasTypeToken(epubType, "z3998:poem") || hasTypeToken(epubType, "z3998:verse"))
        ) {
          poemStartDepth = elementDepth;
        }

        // Table handling suppresses duplicate block emission inside cells.
        if (tableState !== null) {
          if (tableState.rowDepth === 0 && name === "tr") {
            tableState.rowDepth = elementDepth;
            tableState.cells = [];
            return;
          }
          if (
            tableState.rowDepth > 0 &&
            tableState.cellDepth === 0 &&
            (name === "td" || name === "th")
          ) {
            tableState.cellDepth = elementDepth;
            tableState.cellText = "";
            return;
          }
          if (
            tableState.cellDepth > 0 &&
            (name === "br" || name === "p" || name === "div" || name === "li")
          ) {
            if (tableState.cellText && !/\s$/.test(tableState.cellText)) {
              tableState.cellText += " ";
            }
          }
          return;
        }

        if (name === "table") {
          flushTopInlineFrame();
          tableState = {
            tableDepth: elementDepth,
            rowDepth: 0,
            cellDepth: 0,
            cells: [],
            cellText: "",
          };
          return;
        }

        if (poetryCapture !== null) {
          if (name === "br") {
            poetryCapture.lines.push(poetryCapture.currentLine);
            poetryCapture.currentLine = "";
          }
          return;
        }

        if (headingCapture !== null) {
          if (name === "br" && headingCapture.text && !/\s$/.test(headingCapture.text)) {
            headingCapture.text += " ";
          }
          return;
        }

        if (/^h([1-6])$/.test(name)) {
          flushTopInlineFrame();
          const level = Number(name.slice(1)) as 1 | 2 | 3 | 4 | 5 | 6;
          headingCapture = { depth: elementDepth, level, text: "" };
          return;
        }

        if (name === "hr") {
          emitDivider();
          return;
        }

        if (poemStartDepth > 0 && name === "p") {
          flushTopInlineFrame();
          poetryCapture = { depth: elementDepth, lines: [], currentLine: "" };
          return;
        }

        if (BLOCK_BOUNDARY_TAGS.has(name)) {
          flushTopInlineFrame();
          if (INLINE_CONTAINER_TAGS.has(name)) {
            blockStack.push({
              depth: elementDepth,
              tag: name,
              classAttr: attrs.class ?? "",
              text: "",
              hadStrippedMedia: false,
            });
          }
          return;
        }

        if (name === "br") {
          const top = blockStack[blockStack.length - 1];
          if (top && top.text && !/\s$/.test(top.text)) {
            top.text += " ";
          }
        }
      },
      ontext(data) {
        if (elementDepth > MAX_ELEMENT_DEPTH) return;
        if (headTitleStartDepth > 0) {
          headTitleBuf += data;
          return;
        }
        if (isSuppressed() || bodyStartDepth === 0) return;

        if (tableState !== null) {
          if (tableState.cellDepth > 0) {
            tableState.cellText += data;
          }
          return;
        }
        if (poetryCapture !== null) {
          poetryCapture.currentLine += data;
          return;
        }
        if (headingCapture !== null) {
          headingCapture.text += data;
          return;
        }
        const top = blockStack[blockStack.length - 1];
        if (top) {
          top.text += data;
        }
      },
      onclosetag(rawName) {
        const name = rawName.toLowerCase();
        if (elementDepth > MAX_ELEMENT_DEPTH) {
          elementDepth -= 1;
          return;
        }

        if (headTitleStartDepth > 0 && elementDepth === headTitleStartDepth && name === "title") {
          const clean = collapseText(headTitleBuf);
          if (clean) {
            capturedHeadTitle = truncateCodePoints(clean, MAX_METADATA_CODE_POINTS);
          }
          headTitleStartDepth = 0;
          headTitleBuf = "";
          elementDepth -= 1;
          return;
        }

        if (headStartDepth > 0 && elementDepth === headStartDepth && name === "head") {
          headStartDepth = 0;
          elementDepth -= 1;
          return;
        }

        if (skipStartDepth > 0 && elementDepth === skipStartDepth) {
          skipStartDepth = 0;
          elementDepth -= 1;
          return;
        }
        if (hiddenStartDepth > 0 && elementDepth === hiddenStartDepth) {
          hiddenStartDepth = 0;
          elementDepth -= 1;
          return;
        }
        if (navStripStartDepth > 0 && elementDepth === navStripStartDepth) {
          navStripStartDepth = 0;
          elementDepth -= 1;
          return;
        }
        if (noterefStartDepth > 0 && elementDepth === noterefStartDepth) {
          noterefStartDepth = 0;
          elementDepth -= 1;
          return;
        }

        if (tableState !== null) {
          if (tableState.cellDepth > 0 && elementDepth === tableState.cellDepth) {
            const cleanCell = collapseText(tableState.cellText);
            if (cleanCell) tableState.cells.push(cleanCell);
            tableState.cellDepth = 0;
            tableState.cellText = "";
          } else if (tableState.rowDepth > 0 && elementDepth === tableState.rowDepth) {
            if (tableState.cells.length > 0) {
              pushBlock({
                kind: "prose",
                runs: [{ kind: "text", text: tableState.cells.join(" — ") }],
              });
            }
            tableState.rowDepth = 0;
            tableState.cells = [];
          } else if (elementDepth === tableState.tableDepth) {
            tableState = null;
          }
          elementDepth -= 1;
          return;
        }

        if (poetryCapture !== null && elementDepth === poetryCapture.depth) {
          poetryCapture.lines.push(poetryCapture.currentLine);
          const cleanedLines = poetryCapture.lines
            .map((l) => collapseText(l))
            .filter(Boolean);
          if (cleanedLines.length > 0) {
            pushBlock({
              kind: "poetry",
              lines: cleanedLines.map((lineText) => [{ kind: "text", text: lineText }]),
            });
          }
          poetryCapture = null;
          elementDepth -= 1;
          return;
        }

        if (headingCapture !== null && elementDepth === headingCapture.depth) {
          const clean = collapseText(headingCapture.text);
          if (clean) {
            if (!firstHeading && pgHeaderStartDepth === 0 && pgFooterStartDepth === 0) {
              firstHeading = truncateCodePoints(clean, MAX_METADATA_CODE_POINTS);
            }
            pushBlock({
              kind: "heading",
              level: headingCapture.level,
              runs: [{ kind: "text", text: clean }],
            });
          }
          headingCapture = null;
          elementDepth -= 1;
          return;
        }

        const top = blockStack[blockStack.length - 1];
        if (top && elementDepth === top.depth) {
          const frame = blockStack.pop()!;
          const clean = collapseText(frame.text);
          if (frame.tag === "p" && !frame.hadStrippedMedia) {
            if (
              DIVIDER_CLASS_RE.test(frame.classAttr) ||
              (clean && DIVIDER_TEXT_RE.test(clean))
            ) {
              pushBlock({ kind: "divider" });
              if (pgHeaderStartDepth > 0 && elementDepth === pgHeaderStartDepth) {
                pgHeaderStartDepth = 0;
              }
              if (pgFooterStartDepth > 0 && elementDepth === pgFooterStartDepth) {
                pgFooterStartDepth = 0;
              }
              elementDepth -= 1;
              return;
            }
          }
          if (clean) {
            pushBlock({ kind: "prose", runs: [{ kind: "text", text: clean }] });
          }
        }

        if (pgHeaderStartDepth > 0 && elementDepth === pgHeaderStartDepth) {
          pgHeaderStartDepth = 0;
        }
        if (pgFooterStartDepth > 0 && elementDepth === pgFooterStartDepth) {
          pgFooterStartDepth = 0;
        }

        if (poemStartDepth > 0 && elementDepth === poemStartDepth) {
          poemStartDepth = 0;
        }
        if (bodyStartDepth > 0 && elementDepth === bodyStartDepth && name === "body") {
          bodyStartDepth = 0;
        }
        elementDepth -= 1;
      },
    },
    { xmlMode: false, recognizeSelfClosing: true, decodeEntities: true },
  );

  await zip.readEntryTextStream(
    path,
    MAX_SPINE_XHTML_BYTES,
    (chunk) => {
      parser.write(chunk);
    },
    { signal: options.signal, isCancelled: options.isCancelled },
  );
  parser.end();

  // In-band fallback when structural #pg-header / #pg-footer markers are absent.
  let mainBlocks = bodyBlocks;
  if (pgHeaderBlocks.length === 0) {
    const startIdx = mainBlocks.findIndex((b) =>
      PG_START_MARKER_RE.test(blockPlainText(b)),
    );
    if (startIdx >= 0) {
      pgHeaderBlocks.push(...mainBlocks.slice(0, startIdx + 1));
      mainBlocks = mainBlocks.slice(startIdx + 1);
    }
  }
  if (pgFooterBlocks.length === 0) {
    const endIdx = mainBlocks.findIndex((b) =>
      PG_END_MARKER_RE.test(blockPlainText(b)),
    );
    if (endIdx >= 0) {
      pgFooterBlocks.push(...mainBlocks.slice(endIdx));
      mainBlocks = mainBlocks.slice(0, endIdx);
    }
  }

  let role: EpubRole = "bodymatter";
  let hasExplicitRole = false;
  if (!options.linear) {
    role = "backmatter";
    hasExplicitRole = true;
  } else if (options.isNavDocument) {
    role = "frontmatter";
    hasExplicitRole = true;
  } else if (options.landmarkRole) {
    role = options.landmarkRole;
    hasExplicitRole = true;
  } else if (bodyRole) {
    role = bodyRole;
    hasExplicitRole = true;
  } else if (topSectionCount === 1 && firstSectionRole) {
    role = firstSectionRole;
    hasExplicitRole = true;
  }

  const sections: ExtractedSection[] = [];
  if (isPlayableBlocks(pgHeaderBlocks)) {
    sections.push({
      slugOverride: "pg-header",
      titleOverride: "Project Gutenberg Header",
      role: "frontmatter",
      hasExplicitRole: true,
      hasProseOrPoetry: true,
      blocks: pgHeaderBlocks,
    });
  }
  if (isPlayableBlocks(mainBlocks)) {
    sections.push({
      role,
      hasExplicitRole,
      hasProseOrPoetry: mainBlocks.some(
        (b) => b.kind === "prose" || b.kind === "poetry",
      ),
      blocks: mainBlocks,
    });
  }
  if (isPlayableBlocks(pgFooterBlocks)) {
    sections.push({
      slugOverride: "pg-footer",
      titleOverride: "Project Gutenberg License",
      role: "backmatter",
      hasExplicitRole: true,
      hasProseOrPoetry: true,
      blocks: pgFooterBlocks,
    });
  }

  const playable = sections.length > 0;
  return {
    playable,
    sections,
    headTitle: capturedHeadTitle,
    firstHeading,
    strippedNavOnly: options.isNavDocument && sawAnyNavStripped && !playable,
  };
}

function defaultMeasureUnitBytes(unit: EpubUnit): number {
  return utf8Bytes(JSON.stringify(unit));
}

function jsonInnerStringBytes(str: string): number {
  return utf8Bytes(JSON.stringify(str)) - 2;
}

function splitTextToJsonBudget(
  text: string,
  budgetBytes: number,
  wrapBlock: (chunkText: string) => EpubBlock,
  makeUnit: (blocks: EpubBlock[]) => EpubUnit,
  measure: (unit: EpubUnit) => number,
): EpubBlock[] {
  const baseBytes = measure(makeUnit([wrapBlock("")]));
  const maxInnerBytes = budgetBytes - baseBytes;
  if (maxInnerBytes <= 0) {
    throw new EpubError("limit_exceeded", "Single unit envelope exceeds 1 MiB JSON cap.");
  }

  if (jsonInnerStringBytes(text) <= maxInnerBytes && measure(makeUnit([wrapBlock(text)])) <= budgetBytes) {
    return [wrapBlock(text)];
  }

  // Fallback 1: split on sentence boundaries in O(N) time.
  const sentences = text.match(/[^.!?…\n]+(?:[.!?…]+["'”’)\]]*|$)/g) ?? [text];
  const sentenceChunks: string[] = [];
  let cur = "";
  let curInnerBytes = 0;

  for (const rawSent of sentences) {
    const sent = rawSent.trim();
    if (!sent) continue;
    const sentBytes = jsonInnerStringBytes(sent);
    if (cur && curInnerBytes + 1 + sentBytes > maxInnerBytes) {
      sentenceChunks.push(cur);
      cur = sent;
      curInnerBytes = sentBytes;
    } else {
      cur = cur ? `${cur} ${sent}` : sent;
      curInnerBytes = curInnerBytes > 0 ? curInnerBytes + 1 + sentBytes : sentBytes;
    }
  }
  if (cur) sentenceChunks.push(cur);

  // Fallback 2 & 3: split oversized sentences by words -> Unicode code points in O(N) time.
  const finalBlocks: EpubBlock[] = [];
  const pushVerified = (chunkText: string): void => {
    const blk = wrapBlock(chunkText);
    if (measure(makeUnit([blk])) > budgetBytes) {
      throw new EpubError("limit_exceeded", "Finalized chunk exceeds 1 MiB JSON cap.");
    }
    finalBlocks.push(blk);
  };

  for (const chunk of sentenceChunks) {
    if (jsonInnerStringBytes(chunk) <= maxInnerBytes) {
      pushVerified(chunk);
      continue;
    }
    const words = chunk.split(/\s+/).filter(Boolean);
    let wordBuf = "";
    let wordBufBytes = 0;

    for (const word of words) {
      const wordBytes = jsonInnerStringBytes(word);
      if (wordBuf && wordBufBytes + 1 + wordBytes > maxInnerBytes) {
        pushVerified(wordBuf);
        wordBuf = word;
        wordBufBytes = wordBytes;
      } else {
        wordBuf = wordBuf ? `${wordBuf} ${word}` : word;
        wordBufBytes = wordBufBytes > 0 ? wordBufBytes + 1 + wordBytes : wordBytes;
      }

      if (wordBufBytes > maxInnerBytes) {
        // Oversized single word: slice safely on Unicode code points measuring JSON-escaped bytes.
        let cpBuf = "";
        let cpBytes = 0;
        for (const ch of wordBuf) {
          const chBytes = jsonInnerStringBytes(ch);
          if (cpBuf && cpBytes + chBytes > maxInnerBytes) {
            pushVerified(cpBuf);
            cpBuf = ch;
            cpBytes = chBytes;
          } else {
            cpBuf += ch;
            cpBytes += chBytes;
          }
        }
        wordBuf = cpBuf;
        wordBufBytes = cpBytes;
      }
    }

    if (wordBuf) {
      pushVerified(wordBuf);
    }
  }

  return finalBlocks;
}

function splitOversizedBlock(
  block: EpubBlock,
  budgetBytes: number,
  makeUnit: (blocks: EpubBlock[]) => EpubUnit,
  measure: (unit: EpubUnit) => number,
): EpubBlock[] {
  if (block.kind === "divider") return [block];
  if (block.kind === "heading") {
    const text = block.runs.map((r) => r.text).join("");
    return splitTextToJsonBudget(
      text,
      budgetBytes,
      (t) => ({ kind: "heading", level: block.level, runs: [{ kind: "text", text: t }] }),
      makeUnit,
      measure,
    );
  }
  if (block.kind === "prose") {
    const text = block.runs.map((r) => r.text).join("");
    return splitTextToJsonBudget(
      text,
      budgetBytes,
      (t) => ({ kind: "prose", runs: [{ kind: "text", text: t }] }),
      makeUnit,
      measure,
    );
  }
  // Poetry: split by line groups in O(N) time, then fall back per giant line.
  const out: EpubBlock[] = [];
  const emptyPoetryBytes = measure(makeUnit([{ kind: "poetry", lines: [] }]));
  let lineBuf: EpubRun[][] = [];
  let approxPoetryBytes = emptyPoetryBytes;

  for (const line of block.lines) {
    const lineDelta = utf8Bytes(JSON.stringify(line)) + 1;
    if (lineBuf.length > 0 && approxPoetryBytes + lineDelta > budgetBytes) {
      const blk: EpubBlock = { kind: "poetry", lines: lineBuf };
      if (measure(makeUnit([blk])) <= budgetBytes) {
        out.push(blk);
      } else {
        for (const l of lineBuf) {
          const lt = l.map((r) => r.text).join("");
          out.push(
            ...splitTextToJsonBudget(
              lt,
              budgetBytes,
              (t) => ({ kind: "poetry", lines: [[{ kind: "text", text: t }]] }),
              makeUnit,
              measure,
            ),
          );
        }
      }
      lineBuf = [line];
      approxPoetryBytes = emptyPoetryBytes + lineDelta;
    } else {
      lineBuf.push(line);
      approxPoetryBytes += lineDelta;
    }

    if (lineBuf.length === 1 && emptyPoetryBytes + lineDelta > budgetBytes) {
      const lineText = lineBuf[0].map((r) => r.text).join("");
      out.push(
        ...splitTextToJsonBudget(
          lineText,
          budgetBytes,
          (t) => ({ kind: "poetry", lines: [[{ kind: "text", text: t }]] }),
          makeUnit,
          measure,
        ),
      );
      lineBuf = [];
      approxPoetryBytes = emptyPoetryBytes;
    }
  }
  if (lineBuf.length > 0) {
    const blk: EpubBlock = { kind: "poetry", lines: lineBuf };
    if (measure(makeUnit([blk])) > budgetBytes) {
      throw new EpubError("limit_exceeded", "Poetry block chunk exceeds 1 MiB JSON cap.");
    }
    out.push(blk);
  }
  return out;
}

/**
 * Splits extracted chapter blocks into serialized JSON-bounded `EpubUnit` chunks
 * (`targetUnitBytes` ~ 900 KiB, verified `<= maxUnitBytes` = 1 MiB).
 */
export function partitionSpineIntoUnits(input: {
  spineIndex: number;
  baseSlug: string;
  baseTitle: string;
  role: EpubRole;
  language: string;
  blocks: EpubBlock[];
  warnings: WarningCollector;
  targetUnitBytes?: number;
  maxUnitBytes?: number;
  measureUnitBytes?: (unit: EpubUnit) => number;
}): EpubUnit[] {
  const maxBytes = input.maxUnitBytes ?? DEFAULT_MAX_UNIT_BYTES;
  const targetBytes = Math.min(input.targetUnitBytes ?? DEFAULT_TARGET_UNIT_BYTES, maxBytes);
  const measure = input.measureUnitBytes ?? defaultMeasureUnitBytes;
  const cleanTitle =
    truncateCodePoints(input.baseTitle.trim(), MAX_METADATA_CODE_POINTS) || "Section";
  const unitSlug = normalizeSlug(input.baseSlug, "section");
  const warnList = input.warnings.toArray();

  const makeCandidate = (
    chunkBlocks: EpubBlock[],
    partIndex?: number,
    partCount?: number,
  ): EpubUnit => {
    const titleSuffix =
      partCount && partCount > 1 && partIndex
        ? ` (Part ${partIndex}/${partCount})`
        : "";
    const title = `${truncateCodePoints(cleanTitle, MAX_METADATA_CODE_POINTS - titleSuffix.length)}${titleSuffix}`;
    return {
      unitSlug,
      spineIndex: input.spineIndex,
      ...(partIndex !== undefined ? { partIndex } : {}),
      ...(partCount !== undefined ? { partCount } : {}),
      title,
      role: input.role,
      language: input.language,
      byteSizeEstimate: 0,
      blocks: chunkBlocks,
      warnings: warnList,
    };
  };

  // Reserve envelope bytes using a generous placeholder part marker (`999/999`).
  const baseEnvelopeBytes = measure(makeCandidate([], 999, 999));
  if (baseEnvelopeBytes >= maxBytes) {
    throw new EpubError("limit_exceeded", "Unit metadata envelope exceeds 1 MiB limit.");
  }

  // Expand any individual block that would breach `maxBytes` even alone.
  const expandedBlocks: EpubBlock[] = [];
  for (const blk of input.blocks) {
    const soloBytes = measure(makeCandidate([blk], 999, 999));
    if (soloBytes <= maxBytes) {
      expandedBlocks.push(blk);
    } else {
      expandedBlocks.push(
        ...splitOversizedBlock(
          blk,
          maxBytes,
          (b) => makeCandidate(b, 999, 999),
          measure,
        ),
      );
    }
  }

  // Partition greedily using O(1) per-block JSON byte deltas, verifying full envelope on flush.
  const chunks: EpubBlock[][] = [];
  let curBlocks: EpubBlock[] = [];
  let approxBytes = baseEnvelopeBytes;

  for (const blk of expandedBlocks) {
    const delta = utf8Bytes(JSON.stringify(blk)) + 1;
    if (curBlocks.length > 0 && approxBytes + delta > targetBytes) {
      chunks.push(curBlocks);
      curBlocks = [blk];
      approxBytes = baseEnvelopeBytes + delta;
    } else {
      curBlocks.push(blk);
      approxBytes += delta;
    }
  }
  if (curBlocks.length > 0) {
    chunks.push(curBlocks);
  }

  // Verify exact finalized sizes (trim trailing blocks to overflow chunk if an estimate was tight).
  const verifiedChunks: EpubBlock[][] = [];
  for (let i = 0; i < chunks.length; i += 1) {
    const chunk = [...chunks[i]];
    while (chunk.length > 1 && measure(makeCandidate(chunk, i + 1, chunks.length + 10)) > maxBytes) {
      const moved = chunk.pop()!;
      if (i + 1 < chunks.length) {
        chunks[i + 1].unshift(moved);
      } else {
        chunks.push([moved]);
      }
    }
    verifiedChunks.push(chunk);
  }

  const totalParts = verifiedChunks.length;
  return verifiedChunks.map((chunk, idx) => {
    const unit = makeCandidate(
      chunk,
      totalParts > 1 ? idx + 1 : undefined,
      totalParts > 1 ? totalParts : undefined,
    );
    const actualBytes = measure(unit);
    if (actualBytes > maxBytes) {
      throw new EpubError("limit_exceeded", "Finalized EPUB unit exceeds 1 MiB JSON cap.");
    }
    unit.byteSizeEstimate = actualBytes;
    return unit;
  });
}
