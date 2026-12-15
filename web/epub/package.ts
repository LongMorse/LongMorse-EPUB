import { Parser } from "htmlparser2";
import {
  EpubError,
  MAX_MANIFEST_ITEMS,
  MAX_METADATA_CODE_POINTS,
  MAX_SPINE_ITEMS,
  type WarningCollector,
  localTagName,
  normalizeLanguage,
  truncateCodePoints,
} from "./types.js";
import { resolveArchiveUri } from "./zip.js";

export interface ManifestItem {
  id: string;
  path: string;
  mediaType: string;
  properties: string[];
  external: boolean;
}

export interface SpineEntry {
  spineIndex: number;
  idref: string;
  path: string;
  mediaType: string;
  linear: boolean;
  isNav: boolean;
}

export interface ParsedOpf {
  opfPath: string;
  title: string;
  creators: string[];
  language: string;
  manifestById: Map<string, ManifestItem>;
  manifestByPath: Map<string, ManifestItem>;
  navPath?: string;
  ncxPath?: string;
  spine: SpineEntry[];
}

const PLAYABLE_SPINE_MEDIA_TYPES = new Set<string>([
  "application/xhtml+xml",
  "text/html",
  "application/x-dtbook+xml",
]);

function hasHtmlExtension(path: string): boolean {
  const lower = path.toLowerCase();
  return (
    lower.endsWith(".xhtml") ||
    lower.endsWith(".html") ||
    lower.endsWith(".htm")
  );
}

/** Parses `META-INF/container.xml` and resolves the primary OPF path. */
export function parseContainerXml(xmlText: string): string {
  let firstPath: string | null = null;
  let oebpsPath: string | null = null;
  let sawParseError = false;

  const parser = new Parser(
    {
      onopentag(rawName, attrs) {
        if (localTagName(rawName) !== "rootfile") return;
        const fullPath = attrs["full-path"] ?? attrs["FULL-PATH"] ?? "";
        const mediaType = (attrs["media-type"] ?? attrs["MEDIA-TYPE"] ?? "").trim().toLowerCase();
        if (!fullPath) return;
        if (!firstPath) firstPath = fullPath;
        if (mediaType === "application/oebps-package+xml" && !oebpsPath) {
          oebpsPath = fullPath;
        }
      },
      onerror() {
        sawParseError = true;
      },
    },
    { xmlMode: true, decodeEntities: true },
  );

  parser.write(xmlText);
  parser.end();

  const chosen = oebpsPath ?? firstPath;
  if (sawParseError || !chosen) {
    throw new EpubError("invalid_format", "META-INF/container.xml lacks a valid OPF rootfile.");
  }
  return resolveArchiveUri("", chosen);
}

/** Parses an OPF `<package>` XML document into normalized metadata, manifest, and spine. */
export function parseOpfXml(
  opfXml: string,
  opfPath: string,
  warnings: WarningCollector,
  languageHint?: string,
): ParsedOpf {
  interface TitleCandidate {
    id?: string;
    text: string;
  }

  let sawPackage = false;
  let insideMetadata = false;
  let insideManifest = false;
  let insideSpine = false;
  let captureTag: "title" | "creator" | "language" | "meta" | null = null;
  let captureTitleId: string | undefined;
  let captureMetaRefines: string | undefined;
  let captureMetaProp: string | undefined;
  let textBuf = "";

  const titles: TitleCandidate[] = [];
  const mainTitleIds = new Set<string>();
  const creators: string[] = [];
  const rawLanguages: string[] = [];

  const manifestById = new Map<string, ManifestItem>();
  const manifestByPath = new Map<string, ManifestItem>();
  const rawItemrefs: Array<{ idref: string; linear: boolean }> = [];
  let spineTocAttr: string | undefined;
  let parseFailure: { code: "invalid_format" | "limit_exceeded"; message: string } | null = null;

  const parser = new Parser(
    {
      onopentag(rawName, attrs) {
        if (parseFailure) return;
        const name = localTagName(rawName);
        if (name === "package") {
          sawPackage = true;
          return;
        }
        if (name === "metadata") {
          insideMetadata = true;
          return;
        }
        if (name === "manifest") {
          insideManifest = true;
          return;
        }
        if (name === "spine") {
          insideSpine = true;
          const tocVal = attrs.toc?.trim();
          if (tocVal) spineTocAttr = tocVal;
          return;
        }

        if (insideMetadata) {
          if (name === "title") {
            captureTag = "title";
            captureTitleId = attrs.id?.trim() || undefined;
            textBuf = "";
          } else if (name === "creator") {
            captureTag = "creator";
            textBuf = "";
          } else if (name === "language") {
            captureTag = "language";
            textBuf = "";
          } else if (name === "meta") {
            captureTag = "meta";
            captureMetaRefines = attrs.refines?.trim();
            captureMetaProp = attrs.property?.trim();
            textBuf = "";
          }
          return;
        }

        if (insideManifest && name === "item") {
          if (manifestById.size >= MAX_MANIFEST_ITEMS) {
            parseFailure = { code: "limit_exceeded", message: "OPF manifest exceeds 2,000 items limit." };
            return;
          }
          const id = attrs.id?.trim() ?? "";
          const rawHref = attrs.href?.trim() ?? "";
          const mediaType = (attrs["media-type"] ?? "").trim().toLowerCase();
          const properties = (attrs.properties ?? "")
            .split(/\s+/)
            .map((p) => p.trim().toLowerCase())
            .filter(Boolean);
          if (!id || !rawHref) return;

          if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(rawHref)) {
            manifestById.set(id, {
              id,
              path: rawHref,
              mediaType,
              properties,
              external: true,
            });
            return;
          }

          const resolved = resolveArchiveUri(opfPath, rawHref);
          const item: ManifestItem = {
            id,
            path: resolved,
            mediaType,
            properties,
            external: false,
          };
          manifestById.set(id, item);
          if (!manifestByPath.has(resolved)) {
            manifestByPath.set(resolved, item);
          }
          return;
        }

        if (insideSpine && name === "itemref") {
          const idref = attrs.idref?.trim() ?? "";
          if (!idref) return;
          const linear = (attrs.linear ?? "yes").trim().toLowerCase() !== "no";
          rawItemrefs.push({ idref, linear });
        }
      },
      ontext(data) {
        if (captureTag) {
          textBuf += data;
        }
      },
      onclosetag(rawName) {
        const name = localTagName(rawName);
        if (captureTag && name === captureTag) {
          const trimmed = textBuf.replace(/\s+/g, " ").trim();
          if (captureTag === "title" && trimmed) {
            titles.push({
              id: captureTitleId,
              text: truncateCodePoints(trimmed, MAX_METADATA_CODE_POINTS),
            });
          } else if (captureTag === "creator" && trimmed) {
            creators.push(truncateCodePoints(trimmed, MAX_METADATA_CODE_POINTS));
          } else if (captureTag === "language" && trimmed) {
            rawLanguages.push(trimmed);
          } else if (
            captureTag === "meta" &&
            captureMetaProp === "title-type" &&
            trimmed.toLowerCase() === "main" &&
            captureMetaRefines?.startsWith("#")
          ) {
            mainTitleIds.add(captureMetaRefines.slice(1));
          }
          captureTag = null;
          textBuf = "";
          return;
        }

        if (name === "metadata") insideMetadata = false;
        else if (name === "manifest") insideManifest = false;
        else if (name === "spine") insideSpine = false;
      },
      onerror(err) {
        if (!parseFailure) {
          parseFailure = { code: "invalid_format", message: err.message || "Malformed OPF XML." };
        }
      },
    },
    { xmlMode: true, decodeEntities: true },
  );

  parser.write(opfXml);
  parser.end();

  if (parseFailure !== null) {
    const failure = parseFailure as { code: "invalid_format" | "limit_exceeded"; message: string };
    throw new EpubError(failure.code, failure.message);
  }
  if (!sawPackage) {
    throw new EpubError("invalid_format", "OPF document missing <package> root element.");
  }

  const mainTitle = titles.find((t) => t.id && mainTitleIds.has(t.id));
  const title = mainTitle?.text ?? titles[0]?.text ?? "";

  let language: string | undefined;
  for (const cand of rawLanguages) {
    language = normalizeLanguage(cand);
    if (language) break;
  }
  if (!language) {
    const hintLang = normalizeLanguage(languageHint);
    if (hintLang) {
      language = hintLang;
    } else {
      language = "en";
    }
    warnings.add("Missing or non-BCP-47 dc:language in OPF; using fallback language.");
  }

  let navPath: string | undefined;
  for (const item of manifestById.values()) {
    if (!item.external && item.properties.includes("nav")) {
      navPath = item.path;
      break;
    }
  }

  let ncxPath: string | undefined;
  if (spineTocAttr) {
    const tocItem = manifestById.get(spineTocAttr);
    if (tocItem && !tocItem.external) {
      ncxPath = tocItem.path;
    }
  }
  if (!ncxPath) {
    for (const item of manifestById.values()) {
      if (!item.external && item.mediaType === "application/x-dtbncx+xml") {
        ncxPath = item.path;
        break;
      }
    }
  }

  const spine: SpineEntry[] = [];
  const spineIdxByPath = new Map<string, number>();
  for (const ref of rawItemrefs) {
    const item = manifestById.get(ref.idref);
    if (!item || item.external) {
      warnings.add(`Skipped missing or external spine itemref: ${ref.idref}`);
      continue;
    }
    const playableMime =
      PLAYABLE_SPINE_MEDIA_TYPES.has(item.mediaType) ||
      (!item.mediaType && hasHtmlExtension(item.path));
    if (!playableMime) {
      warnings.add(`Skipped non-HTML spine item: ${item.path}`);
      continue;
    }

    const existingIdx = spineIdxByPath.get(item.path);
    if (existingIdx !== undefined) {
      if (ref.linear) {
        spine[existingIdx].linear = true;
      }
      continue;
    }

    if (spine.length >= MAX_SPINE_ITEMS) {
      throw new EpubError("limit_exceeded", "EPUB spine exceeds 2,000 items limit.");
    }
    const idx = spine.length;
    spineIdxByPath.set(item.path, idx);
    spine.push({
      spineIndex: idx,
      idref: ref.idref,
      path: item.path,
      mediaType: item.mediaType,
      linear: ref.linear,
      isNav: item.properties.includes("nav"),
    });
  }

  return {
    opfPath,
    title,
    creators,
    language,
    manifestById,
    manifestByPath,
    navPath,
    ncxPath,
    spine,
  };
}
