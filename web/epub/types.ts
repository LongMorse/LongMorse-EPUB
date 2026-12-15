export type EpubErrorCode =
  | "invalid_format"
  | "limit_exceeded"
  | "cancelled"
  | "unsupported_encoding";

/** Typed parser failure mapped cleanly by callers (e.g., Web Worker error codes). */
export class EpubError extends Error {
  readonly code: EpubErrorCode;

  constructor(code: EpubErrorCode, message: string) {
    super(message);
    this.name = "EpubError";
    this.code = code;
  }
}

export type EpubRole = "frontmatter" | "bodymatter" | "backmatter";

export interface EpubRun {
  kind: "text";
  text: string;
}

export type EpubBlock =
  | { kind: "heading"; level: 1 | 2 | 3 | 4 | 5 | 6; runs: EpubRun[] }
  | { kind: "prose"; runs: EpubRun[] }
  | { kind: "poetry"; lines: EpubRun[][] }
  | { kind: "divider" };

export interface EpubUnit {
  unitSlug: string;
  spineIndex: number;
  partIndex?: number;
  partCount?: number;
  title: string;
  role: EpubRole;
  language: string;
  byteSizeEstimate: number;
  blocks: EpubBlock[];
  warnings: string[];
}

export interface EpubTocNode {
  id: string;
  kind: "group" | "unit";
  title: string;
  role?: EpubRole;
  unitSlug?: string;
  spineIndex?: number;
  partIndex?: number;
  partCount?: number;
  language?: string;
  byteSizeEstimate?: number;
  children?: EpubTocNode[];
}

export interface RandomAccessReader {
  readonly byteLength: number;
  readRange(offset: number, length: number): Promise<Uint8Array>;
}

export interface EpubParseOptions {
  languageHint?: string;
  fileNameHint?: string;
  maxUnitBytes?: number;
  targetUnitBytes?: number;
  measureUnitBytes?: (unit: EpubUnit) => number;
  onUnit?: (unit: EpubUnit) => Promise<void> | void;
  signal?: AbortSignal;
  isCancelled?: () => boolean;
}

export interface EpubParseResult {
  title: string;
  creators: string[];
  language: string;
  tocTree: EpubTocNode[];
  warnings: string[];
  units?: EpubUnit[];
}

export const MAX_COMPRESSED_ARCHIVE_BYTES = 52_428_800; // 50 MiB
export const MAX_CD_ENTRIES = 2_000;
export const MAX_TOTAL_UNCOMPRESSED_BYTES = 157_286_400; // 150 MiB
export const MAX_CONTAINER_XML_BYTES = 65_536; // 64 KiB
export const MAX_ENCRYPTION_XML_BYTES = 262_144; // 256 KiB
export const MAX_OPF_BYTES = 4_194_304; // 4 MiB
export const MAX_TOC_BYTES = 8_388_608; // 8 MiB
export const MAX_SPINE_XHTML_BYTES = 16_777_216; // 16 MiB
export const MAX_TOC_NODES = 10_000;
export const MAX_TOC_DEPTH = 32;
export const MAX_MANIFEST_ITEMS = 2_000;
export const MAX_SPINE_ITEMS = 2_000;
export const MAX_EMITTED_UNITS = 5_000;
export const MAX_METADATA_CODE_POINTS = 256;
export const MAX_WARNINGS_PER_LIST = 20;
export const DEFAULT_TARGET_UNIT_BYTES = 921_600; // 900 KiB
export const DEFAULT_MAX_UNIT_BYTES = 1_048_576; // 1 MiB

const BCP47_RE = /^[a-zA-Z]{2,3}(?:-[a-zA-Z0-9]{2,8})*$/;

/** Truncates a string on Unicode code-point boundaries without bisecting surrogate pairs. */
export function truncateCodePoints(value: string, maxCodePoints: number): string {
  if (maxCodePoints <= 0) return "";
  let count = 0;
  let endIndex = 0;
  for (const ch of value) {
    if (count >= maxCodePoints) {
      return value.slice(0, endIndex);
    }
    endIndex += ch.length;
    count += 1;
  }
  return value;
}

/** Normalizes arbitrary strings into URL-safe ASCII `[a-z0-9_-]` slugs capped at maxLen. */
export function normalizeSlug(
  raw: string,
  fallback = "section",
  maxLen = 64,
): string {
  const cleaned = raw
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^[-_]+|[-_]+$/g, "");
  const clipped = cleaned.slice(0, maxLen).replace(/[-_]+$/g, "");
  return clipped || fallback;
}

/** Normalizes underscore BCP-47 tags (e.g. `en_US`) and validates against core grammar. */
export function normalizeLanguage(raw: string | undefined): string | undefined {
  if (!raw) return undefined;
  const normalized = raw.trim().replace(/_/g, "-");
  if (!BCP47_RE.test(normalized)) return undefined;
  return normalized;
}

/** Collects bounded, deduplicated non-fatal warnings without inflating document JSON. */
export class WarningCollector {
  private readonly items: string[] = [];
  private readonly seen = new Set<string>();

  add(message: string): void {
    const clean = truncateCodePoints(message.trim(), MAX_METADATA_CODE_POINTS);
    if (!clean || this.seen.has(clean) || this.items.length >= MAX_WARNINGS_PER_LIST) {
      return;
    }
    this.seen.add(clean);
    this.items.push(clean);
  }

  toArray(): string[] {
    return [...this.items];
  }
}

/** Returns local tag name without any XML namespace prefix (`dc:title` -> `title`). */
export function localTagName(rawName: string): string {
  const idx = rawName.indexOf(":");
  const local = idx >= 0 ? rawName.slice(idx + 1) : rawName;
  return local.toLowerCase();
}

/** Throws `EpubError("cancelled")` when cancellation was requested. */
export function throwIfCancelled(options?: {
  signal?: AbortSignal;
  isCancelled?: () => boolean;
}): void {
  if (options?.signal?.aborted || options?.isCancelled?.()) {
    throw new EpubError("cancelled", "EPUB parsing cancelled.");
  }
}
