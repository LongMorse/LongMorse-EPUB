import { Parser } from "htmlparser2";
import type { ParsedOpf } from "./package.js";
import {
  EpubError,
  type EpubRole,
  type EpubTocNode,
  MAX_METADATA_CODE_POINTS,
  MAX_TOC_DEPTH,
  MAX_TOC_NODES,
  type WarningCollector,
  localTagName,
  normalizeSlug,
  truncateCodePoints,
} from "./types.js";
import { resolveArchiveUri } from "./zip.js";

export interface RawTocEntry {
  title: string;
  href?: string;
  children: RawTocEntry[];
}

export interface ParsedNavigation {
  tocTree: EpubTocNode[];
  landmarkRolesByPath: Map<string, EpubRole>;
  tocTitlesBySpineIndex: Map<number, string>;
}

const BACKMATTER_LANDMARK_TOKENS = new Set<string>([
  "endnotes",
  "footnotes",
  "rearnotes",
  "colophon",
  "copyright-page",
  "afterword",
  "appendix",
  "glossary",
  "bibliography",
  "index",
  "backmatter",
]);

const FRONTMATTER_LANDMARK_TOKENS = new Set<string>([
  "cover",
  "titlepage",
  "halftitlepage",
  "imprint",
  "toc",
  "dedication",
  "epigraph",
  "foreword",
  "preface",
  "introduction",
  "frontmatter",
]);

/** Maps `epub:type` or landmark token strings to `EpubRole`. */
export function roleFromTokens(rawTokens: string | undefined): EpubRole | undefined {
  if (!rawTokens) return undefined;
  const tokens = rawTokens
    .split(/\s+/)
    .map((t) => {
      const colon = t.lastIndexOf(":");
      return (colon >= 0 ? t.slice(colon + 1) : t).trim().toLowerCase();
    })
    .filter(Boolean);

  if (tokens.includes("backmatter")) return "backmatter";
  if (tokens.includes("frontmatter")) return "frontmatter";
  if (tokens.includes("bodymatter")) return "bodymatter";

  for (const tok of tokens) {
    if (BACKMATTER_LANDMARK_TOKENS.has(tok)) return "backmatter";
  }
  for (const tok of tokens) {
    if (FRONTMATTER_LANDMARK_TOKENS.has(tok)) return "frontmatter";
  }
  return undefined;
}

function getAttr(attrs: Record<string, string>, name: string): string | undefined {
  if (attrs[name] !== undefined) return attrs[name];
  const suffix = `:${name}`;
  for (const [k, v] of Object.entries(attrs)) {
    const lower = k.toLowerCase();
    if (lower === name || lower.endsWith(suffix)) {
      return v;
    }
  }
  return undefined;
}

function shouldIgnoreTocHref(rawHref: string | undefined): boolean {
  if (!rawHref) return true;
  const trimmed = rawHref.trim();
  if (!trimmed || trimmed.startsWith("#")) return true;
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(trimmed)) return true;
  return false;
}

function fileStemTitle(path: string): string {
  const base = path.split("/").pop() ?? path;
  return base.replace(/\.(xhtml|html|htm)$/i, "") || "Section";
}

function slugFromPath(path: string): string {
  const base = path.split("/").pop() ?? path;
  const stem = base.replace(/\.(xhtml|html|htm)$/i, "");
  return normalizeSlug(stem, "section");
}

/** Parses EPUB 3 `nav.xhtml` (`toc` tree + `landmarks` roles) via SAX `Parser`. */
export function parseNavXhtml(
  navHtml: string,
  navPath: string,
): { entries: RawTocEntry[]; landmarkRoles: Map<string, EpubRole> } {
  const rootEntries: RawTocEntry[] = [];
  const landmarkRoles = new Map<string, EpubRole>();
  let totalNodes = 0;

  let navMode: "none" | "toc" | "landmarks" = "none";
  let navDepth = 0;
  let elementDepth = 0;

  interface LiFrame {
    entry: RawTocEntry;
    liDepth: number;
    capturedDirectLabel: boolean;
    activeLabelTag: string | null;
    labelDepth: number;
    labelText: string;
    labelHref?: string;
    inNestedList: boolean;
  }
  const liStack: LiFrame[] = [];
  let landmarkHref: string | undefined;
  let landmarkRole: EpubRole | undefined;

  const parser = new Parser(
    {
      onopentag(rawName, attrs) {
        elementDepth += 1;
        const name = rawName.toLowerCase();

        if (name === "nav" && navMode === "none") {
          const epubType = getAttr(attrs, "type") ?? "";
          const roleAttr = (attrs.role ?? "").toLowerCase();
          const typeTokens = epubType
            .split(/\s+/)
            .map((t) => t.toLowerCase())
            .filter(Boolean);
          if (typeTokens.includes("toc") || roleAttr === "doc-toc") {
            navMode = "toc";
            navDepth = elementDepth;
          } else if (typeTokens.includes("landmarks") || roleAttr === "doc-landmarks") {
            navMode = "landmarks";
            navDepth = elementDepth;
          }
          return;
        }

        if (navMode === "landmarks") {
          if (name === "a") {
            landmarkHref = attrs.href?.trim();
            landmarkRole = roleFromTokens(getAttr(attrs, "type"));
          }
          return;
        }

        if (navMode !== "toc") return;

        if (name === "ol") {
          const top = liStack[liStack.length - 1];
          if (top) top.inNestedList = true;
          return;
        }

        if (name === "li") {
          if (totalNodes >= MAX_TOC_NODES || liStack.length >= MAX_TOC_DEPTH) {
            return;
          }
          totalNodes += 1;
          const entry: RawTocEntry = { title: "", children: [] };
          const parent = liStack[liStack.length - 1];
          if (parent) {
            parent.entry.children.push(entry);
          } else {
            rootEntries.push(entry);
          }
          liStack.push({
            entry,
            liDepth: elementDepth,
            capturedDirectLabel: false,
            activeLabelTag: null,
            labelDepth: 0,
            labelText: "",
            inNestedList: false,
          });
          return;
        }

        const top = liStack[liStack.length - 1];
        if (
          top &&
          !top.inNestedList &&
          !top.capturedDirectLabel &&
          top.activeLabelTag === null &&
          (name === "a" || name === "span" || /^h[1-6]$/.test(name))
        ) {
          top.activeLabelTag = name;
          top.labelDepth = elementDepth;
          top.labelText = "";
          top.labelHref = name === "a" ? attrs.href?.trim() : undefined;
        }
      },
      ontext(data) {
        const top = liStack[liStack.length - 1];
        if (top && top.activeLabelTag !== null) {
          top.labelText += data;
        }
      },
      onclosetag(rawName) {
        const name = rawName.toLowerCase();

        if (navMode === "landmarks" && name === "a") {
          if (landmarkRole && !shouldIgnoreTocHref(landmarkHref)) {
            const resolved = resolveArchiveUri(navPath, landmarkHref!);
            if (!landmarkRoles.has(resolved)) {
              landmarkRoles.set(resolved, landmarkRole);
            }
          }
          landmarkHref = undefined;
          landmarkRole = undefined;
        }

        const top = liStack[liStack.length - 1];
        if (top) {
          if (top.activeLabelTag === name && elementDepth === top.labelDepth) {
            const clean = truncateCodePoints(
              top.labelText.replace(/\s+/g, " ").trim(),
              MAX_METADATA_CODE_POINTS,
            );
            top.entry.title = clean;
            top.entry.href = top.labelHref;
            top.activeLabelTag = null;
            top.capturedDirectLabel = true;
          } else if (name === "li" && elementDepth === top.liDepth) {
            liStack.pop();
          }
        }

        if (navMode !== "none" && name === "nav" && elementDepth === navDepth) {
          navMode = "none";
          navDepth = 0;
        }
        elementDepth -= 1;
      },
    },
    { xmlMode: false, recognizeSelfClosing: true, decodeEntities: true },
  );

  parser.write(navHtml);
  parser.end();

  return { entries: rootEntries, landmarkRoles };
}

/** Parses EPUB 2 `toc.ncx` `<navMap>` / `<navPoint>` iteratively via SAX `Parser`. */
export function parseNcxXml(ncxXml: string): RawTocEntry[] {
  const rootEntries: RawTocEntry[] = [];
  let totalNodes = 0;
  let insideNavMap = false;
  let inNavLabelText = false;

  interface PointFrame {
    entry: RawTocEntry;
    labelBuf: string;
  }
  const stack: PointFrame[] = [];

  const parser = new Parser(
    {
      onopentag(rawName, attrs) {
        const name = localTagName(rawName);
        if (name === "navmap") {
          insideNavMap = true;
          return;
        }
        if (!insideNavMap) return;

        if (name === "navpoint") {
          if (totalNodes >= MAX_TOC_NODES || stack.length >= MAX_TOC_DEPTH) {
            return;
          }
          totalNodes += 1;
          const entry: RawTocEntry = { title: "", children: [] };
          const parent = stack[stack.length - 1];
          if (parent) {
            parent.entry.children.push(entry);
          } else {
            rootEntries.push(entry);
          }
          stack.push({ entry, labelBuf: "" });
          return;
        }

        const top = stack[stack.length - 1];
        if (!top) return;

        if (name === "text" && !top.entry.title) {
          inNavLabelText = true;
          top.labelBuf = "";
        } else if (name === "content" && !top.entry.href) {
          const src = attrs.src?.trim();
          if (src) top.entry.href = src;
        }
      },
      ontext(data) {
        const top = stack[stack.length - 1];
        if (top && inNavLabelText) {
          top.labelBuf += data;
        }
      },
      onclosetag(rawName) {
        const name = localTagName(rawName);
        if (name === "navmap") {
          insideNavMap = false;
          return;
        }
        const top = stack[stack.length - 1];
        if (!top) return;

        if (name === "text" && inNavLabelText) {
          inNavLabelText = false;
          top.entry.title = truncateCodePoints(
            top.labelBuf.replace(/\s+/g, " ").trim(),
            MAX_METADATA_CODE_POINTS,
          );
        } else if (name === "navpoint") {
          stack.pop();
        }
      },
    },
    { xmlMode: true, decodeEntities: true },
  );

  parser.write(ncxXml);
  parser.end();

  return rootEntries;
}

/**
 * Matches raw ToC entries against OPF `<spine>`, deduplicates `#fragment`
 * anchors into 1 entry per spine file, promotes parent-with-children links,
 * prunes empty groups iteratively, and orders unlisted / `linear="no"` items.
 */
export function buildNavigationFromOpf(
  opf: ParsedOpf,
  rawNav: { entries: RawTocEntry[]; basePath: string; landmarkRoles?: Map<string, EpubRole> } | null,
  warnings: WarningCollector,
): ParsedNavigation {
  const landmarkRolesByPath = rawNav?.landmarkRoles ?? new Map<string, EpubRole>();
  const spineByPath = new Map<string, (typeof opf.spine)[number]>();
  for (const s of opf.spine) {
    spineByPath.set(s.path, s);
  }

  const seenSpineIndices = new Set<number>();
  const tocTitlesBySpineIndex = new Map<number, string>();
  let nextNodeSeq = 0;

  interface BuildFrame {
    rawChildren: RawTocEntry[];
    index: number;
    outList: EpubTocNode[];
  }

  const rootOut: EpubTocNode[] = [];
  if (rawNav && rawNav.entries.length > 0) {
    const stack: BuildFrame[] = [
      { rawChildren: rawNav.entries, index: 0, outList: rootOut },
    ];
    const basePath = rawNav.basePath;

    while (stack.length > 0) {
      const frame = stack[stack.length - 1];
      if (frame.index >= frame.rawChildren.length) {
        stack.pop();
        continue;
      }
      const raw = frame.rawChildren[frame.index];
      frame.index += 1;

      let matchedSpine: (typeof opf.spine)[number] | undefined;
      if (!shouldIgnoreTocHref(raw.href)) {
        try {
          const resolvedPath = resolveArchiveUri(basePath, raw.href!);
          const cand = spineByPath.get(resolvedPath);
          if (cand && cand.linear) {
            matchedSpine = cand;
          }
        } catch {
          // Ignore unresolvable relative hrefs in ToC without aborting valid books.
        }
      }

      const rawLabel = truncateCodePoints(
        raw.title.trim(),
        MAX_METADATA_CODE_POINTS,
      );

      let unitNode: EpubTocNode | null = null;
      if (matchedSpine && !seenSpineIndices.has(matchedSpine.spineIndex)) {
        seenSpineIndices.add(matchedSpine.spineIndex);
        const unitTitle = rawLabel || fileStemTitle(matchedSpine.path);
        tocTitlesBySpineIndex.set(matchedSpine.spineIndex, unitTitle);
        nextNodeSeq += 1;
        unitNode = {
          id: `toc-u-${nextNodeSeq}`,
          kind: "unit",
          title: unitTitle,
          spineIndex: matchedSpine.spineIndex,
          unitSlug: slugFromPath(matchedSpine.path),
          language: opf.language,
        };
      }

      if (raw.children.length > 0 && stack.length < MAX_TOC_DEPTH) {
        const groupChildren: EpubTocNode[] = [];
        if (unitNode) {
          groupChildren.push(unitNode);
        }
        nextNodeSeq += 1;
        const groupNode: EpubTocNode = {
          id: `toc-g-${nextNodeSeq}`,
          kind: "group",
          title: rawLabel || "Section",
          children: groupChildren,
        };
        frame.outList.push(groupNode);
        stack.push({
          rawChildren: raw.children,
          index: 0,
          outList: groupChildren,
        });
      } else if (unitNode) {
        frame.outList.push(unitNode);
      }
    }
  } else {
    warnings.add("Missing or empty EPUB navigation; falling back to OPF spine order.");
  }

  // Prune empty groups bottom-up iteratively (post-order pass).
  const prunedRoot = pruneEmptyGroups(rootOut);

  // Append any unlisted linear spine items in OPF `<spine>` order.
  for (const s of opf.spine) {
    if (!s.linear || seenSpineIndices.has(s.spineIndex)) continue;
    seenSpineIndices.add(s.spineIndex);
    const title = fileStemTitle(s.path);
    nextNodeSeq += 1;
    prunedRoot.push({
      id: `toc-u-${nextNodeSeq}`,
      kind: "unit",
      title,
      spineIndex: s.spineIndex,
      unitSlug: slugFromPath(s.path),
      language: opf.language,
    });
  }

  // Append OPF `linear="no"` spine items last forcing `role: "backmatter"`.
  for (const s of opf.spine) {
    if (s.linear || seenSpineIndices.has(s.spineIndex)) continue;
    seenSpineIndices.add(s.spineIndex);
    const title = fileStemTitle(s.path);
    nextNodeSeq += 1;
    prunedRoot.push({
      id: `toc-u-${nextNodeSeq}`,
      kind: "unit",
      title,
      role: "backmatter",
      spineIndex: s.spineIndex,
      unitSlug: slugFromPath(s.path),
      language: opf.language,
    });
  }

  if (seenSpineIndices.size > MAX_TOC_NODES) {
    throw new EpubError("limit_exceeded", "EPUB ToC exceeds 10,000 nodes.");
  }

  return {
    tocTree: prunedRoot,
    landmarkRolesByPath,
    tocTitlesBySpineIndex,
  };
}

/** Iteratively removes any `"group"` with zero descendant `"unit"` nodes. */
export function pruneEmptyGroups(nodes: EpubTocNode[]): EpubTocNode[] {
  interface PruneItem {
    node: EpubTocNode;
    visited: boolean;
  }
  const stack: PruneItem[] = nodes.map((node) => ({ node, visited: false }));

  while (stack.length > 0) {
    const item = stack[stack.length - 1];
    if (item.node.kind === "unit") {
      stack.pop();
      continue;
    }
    if (!item.visited) {
      item.visited = true;
      const children = item.node.children ?? [];
      for (let i = children.length - 1; i >= 0; i -= 1) {
        stack.push({ node: children[i], visited: false });
      }
      continue;
    }
    item.node.children = (item.node.children ?? []).filter(
      (c) => c.kind === "unit" || (c.children !== undefined && c.children.length > 0),
    );
    stack.pop();
  }

  return nodes.filter(
    (n) => n.kind === "unit" || (n.children !== undefined && n.children.length > 0),
  );
}
