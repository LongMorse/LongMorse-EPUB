import { Parser } from "htmlparser2";
import {
  EpubError,
  MAX_CD_ENTRIES,
  MAX_COMPRESSED_ARCHIVE_BYTES,
  MAX_ENCRYPTION_XML_BYTES,
  MAX_TOTAL_UNCOMPRESSED_BYTES,
  type RandomAccessReader,
  localTagName,
  throwIfCancelled,
} from "./types.js";

const EOCD_SIGNATURE = 0x06054b50;
const CD_ENTRY_SIGNATURE = 0x02014b50;
const LFH_SIGNATURE = 0x04034b50;
const ZIP64_SENTINEL_16 = 0xffff;
const ZIP64_SENTINEL_32 = 0xffffffff;
const STREAM_CHUNK_BYTES = 65_536;
const EOCD_MAX_SEARCH_BYTES = 65_557;
const ENCRYPTED_FLAGS_MASK = 0x0041; // bit 0 (traditional) | bit 6 (strong encryption)
const UNIX_OS = 3;
const S_IFMT = 0o170000;
const S_IFLNK = 0o120000;

const ALLOWED_FONT_OBFUSCATION_ALGORITHMS = new Set<string>([
  "http://www.idpf.org/2008/embedding",
  "http://ns.adobe.com/pdf/enc#RC",
]);

export interface ZipEntry {
  path: string;
  compressionMethod: number;
  flags: number;
  compressedSize: number;
  uncompressedSize: number;
  lfhOffset: number;
}

export interface ZipArchive {
  readEntryTextStream(
    path: string,
    maxEntryBytes: number,
    onChunk: (chunk: string) => void,
    cancelOpts?: { signal?: AbortSignal; isCancelled?: () => boolean },
  ): Promise<void>;
  readEntryText(
    path: string,
    maxEntryBytes: number,
    cancelOpts?: { signal?: AbortSignal; isCancelled?: () => boolean },
  ): Promise<string>;
  getEntry(path: string): ZipEntry | undefined;
  findExactCaseInsensitive(targetLowerPath: string): ZipEntry | undefined;
}

/** Creates a `RandomAccessReader` over an in-memory `ArrayBuffer`. */
export function createArrayBufferReader(buffer: ArrayBuffer): RandomAccessReader {
  const bytes = new Uint8Array(buffer);
  return {
    byteLength: bytes.byteLength,
    async readRange(offset: number, length: number): Promise<Uint8Array> {
      if (offset < 0 || length < 0 || offset + length > bytes.byteLength) {
        throw new EpubError("invalid_format", "ZIP range read out of bounds.");
      }
      return bytes.subarray(offset, offset + length);
    },
  };
}

/** Creates a `RandomAccessReader` over a `Blob`/`File` using incremental slices. */
export function createBlobReader(blob: Blob): RandomAccessReader {
  return {
    byteLength: blob.size,
    async readRange(offset: number, length: number): Promise<Uint8Array> {
      if (offset < 0 || length < 0 || offset + length > blob.size) {
        throw new EpubError("invalid_format", "ZIP slice read out of bounds.");
      }
      const sliceBuf = await blob.slice(offset, offset + length).arrayBuffer();
      if (sliceBuf.byteLength !== length) {
        throw new EpubError("invalid_format", "Truncated ZIP slice read.");
      }
      return new Uint8Array(sliceBuf);
    },
  };
}

function makeView(bytes: Uint8Array): DataView {
  return new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
}

/**
 * Validates and normalizes a raw ZIP Central Directory entry path.
 * Returns `null` when the entry is a valid zero-byte directory (`.../`).
 */
export function normalizeArchivePath(
  rawName: string,
  meta: {
    compressedSize: number;
    uncompressedSize: number;
    compressionMethod: number;
  },
): string | null {
  if (!rawName || rawName.includes("\0") || rawName.includes("\\")) {
    throw new EpubError("invalid_format", "Invalid ZIP entry path characters.");
  }

  let trimmed = rawName;
  while (trimmed.startsWith("./")) {
    trimmed = trimmed.slice(2);
  }
  if (!trimmed || trimmed.startsWith("/")) {
    throw new EpubError("invalid_format", "Absolute or empty ZIP entry path.");
  }

  const isDir = trimmed.endsWith("/");
  const cleanPart = isDir ? trimmed.slice(0, -1) : trimmed;
  if (!cleanPart) {
    throw new EpubError("invalid_format", "Invalid root directory entry in ZIP.");
  }
  const segments = cleanPart.split("/");
  for (const seg of segments) {
    if (!seg || seg === "." || seg === "..") {
      throw new EpubError("invalid_format", "Disallowed ZIP path traversal or empty segment.");
    }
  }

  if (isDir) {
    if (
      meta.compressedSize !== 0 ||
      meta.uncompressedSize !== 0 ||
      (meta.compressionMethod !== 0 && meta.compressionMethod !== 8)
    ) {
      throw new EpubError("invalid_format", "Non-empty or invalid directory entry in ZIP.");
    }
    return null;
  }

  return segments.join("/");
}

/** Resolves an OPF/ToC/encryption relative URI safely against an archive-relative base path. */
export function resolveArchiveUri(baseFilePath: string, rawHref: string): string {
  const hashIdx = rawHref.indexOf("#");
  let withoutHash = hashIdx >= 0 ? rawHref.slice(0, hashIdx) : rawHref;
  const queryIdx = withoutHash.indexOf("?");
  if (queryIdx >= 0) {
    withoutHash = withoutHash.slice(0, queryIdx);
  }
  if (!withoutHash) {
    return baseFilePath;
  }
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(withoutHash)) {
    throw new EpubError("invalid_format", "Unexpected URI scheme in archive reference.");
  }
  if (withoutHash.includes("\\") || withoutHash.includes("\0")) {
    throw new EpubError("invalid_format", "Invalid path separator in archive URI.");
  }

  let decoded: string;
  try {
    decoded = decodeURIComponent(withoutHash);
  } catch {
    throw new EpubError("invalid_format", "Malformed percent-encoding in archive URI.");
  }
  if (!decoded || decoded.startsWith("/") || decoded.includes("\\") || decoded.includes("\0")) {
    throw new EpubError("invalid_format", "Invalid decoded archive URI.");
  }

  const baseSegments = baseFilePath ? baseFilePath.split("/").slice(0, -1) : [];
  for (const seg of decoded.split("/")) {
    if (!seg || seg === ".") {
      continue;
    }
    if (seg === "..") {
      if (baseSegments.length === 0) {
        throw new EpubError("invalid_format", "Relative archive URI escapes archive root.");
      }
      baseSegments.pop();
      continue;
    }
    baseSegments.push(seg);
  }
  if (baseSegments.length === 0) {
    throw new EpubError("invalid_format", "Empty resolved archive URI.");
  }
  return baseSegments.join("/");
}

interface EocdInfo {
  totalEntries: number;
  cdSize: number;
  cdOffset: number;
}

async function readEocd(reader: RandomAccessReader): Promise<EocdInfo> {
  const fileSize = reader.byteLength;
  if (fileSize < 22) {
    throw new EpubError("invalid_format", "Archive is smaller than minimum ZIP header.");
  }
  if (fileSize > MAX_COMPRESSED_ARCHIVE_BYTES) {
    throw new EpubError("limit_exceeded", "EPUB archive exceeds 50 MiB limit.");
  }

  const searchLen = Math.min(fileSize, EOCD_MAX_SEARCH_BYTES);
  const tailOffset = fileSize - searchLen;
  const tail = await reader.readRange(tailOffset, searchLen);
  const view = makeView(tail);

  let lastInvalidReason: string | null = null;

  for (let rel = searchLen - 22; rel >= 0; rel -= 1) {
    if (view.getUint32(rel, true) !== EOCD_SIGNATURE) {
      continue;
    }
    const commentLen = view.getUint16(rel + 20, true);
    const eocdOffset = tailOffset + rel;
    if (eocdOffset + 22 + commentLen !== fileSize) {
      continue;
    }

    const diskNumber = view.getUint16(rel + 4, true);
    const cdStartDisk = view.getUint16(rel + 6, true);
    const entriesOnDisk = view.getUint16(rel + 8, true);
    const totalEntries = view.getUint16(rel + 10, true);
    const cdSize = view.getUint32(rel + 12, true);
    const cdOffset = view.getUint32(rel + 16, true);

    if (
      diskNumber !== 0 ||
      cdStartDisk !== 0 ||
      entriesOnDisk !== totalEntries
    ) {
      lastInvalidReason = "Multi-disk ZIP archives are not supported.";
      continue;
    }
    if (
      entriesOnDisk === ZIP64_SENTINEL_16 ||
      totalEntries === ZIP64_SENTINEL_16 ||
      cdSize === ZIP64_SENTINEL_32 ||
      cdOffset === ZIP64_SENTINEL_32
    ) {
      lastInvalidReason = "ZIP64 EPUB archives are not supported.";
      continue;
    }
    if (cdOffset + cdSize > eocdOffset) {
      lastInvalidReason = "Central Directory bounds exceed EOCD offset.";
      continue;
    }
    if (totalEntries > 0 && cdSize < totalEntries * 46) {
      lastInvalidReason = "Truncated Central Directory size in EOCD.";
      continue;
    }
    if (totalEntries > 0) {
      const sigBytes = await reader.readRange(cdOffset, 4);
      if (sigBytes.byteLength !== 4 || makeView(sigBytes).getUint32(0, true) !== CD_ENTRY_SIGNATURE) {
        lastInvalidReason = "Central Directory offset does not start with CD signature.";
        continue;
      }
    }
    return { totalEntries, cdSize, cdOffset };
  }

  throw new EpubError(
    "invalid_format",
    lastInvalidReason ?? "Valid ZIP End of Central Directory record not found.",
  );
}

function parseCentralDirectory(
  cdBytes: Uint8Array,
  eocd: EocdInfo,
): { entries: Map<string, ZipEntry>; allEntries: ZipEntry[] } {
  if (eocd.totalEntries > MAX_CD_ENTRIES) {
    throw new EpubError("limit_exceeded", "EPUB contains more than 2,000 ZIP entries.");
  }
  if (cdBytes.byteLength !== eocd.cdSize) {
    throw new EpubError("invalid_format", "Central Directory read size mismatch.");
  }

  const view = makeView(cdBytes);
  const nameDecoder = new TextDecoder("utf-8", { fatal: true });
  const entries = new Map<string, ZipEntry>();
  const allEntries: ZipEntry[] = [];
  let cursor = 0;

  for (let i = 0; i < eocd.totalEntries; i += 1) {
    if (cursor + 46 > cdBytes.byteLength) {
      throw new EpubError("invalid_format", "Truncated Central Directory entry header.");
    }
    if (view.getUint32(cursor, true) !== CD_ENTRY_SIGNATURE) {
      throw new EpubError("invalid_format", "Invalid Central Directory entry signature.");
    }

    const versionMadeBy = view.getUint16(cursor + 4, true);
    const flags = view.getUint16(cursor + 8, true);
    const compressionMethod = view.getUint16(cursor + 10, true);
    const compressedSize = view.getUint32(cursor + 20, true);
    const uncompressedSize = view.getUint32(cursor + 24, true);
    const nameLen = view.getUint16(cursor + 28, true);
    const extraLen = view.getUint16(cursor + 30, true);
    const commentLen = view.getUint16(cursor + 32, true);
    const externalAttrs = view.getUint32(cursor + 38, true);
    const lfhOffset = view.getUint32(cursor + 42, true);

    const recordEnd = cursor + 46 + nameLen + extraLen + commentLen;
    if (recordEnd > cdBytes.byteLength) {
      throw new EpubError("invalid_format", "Central Directory entry extends past CD bounds.");
    }

    if (
      compressedSize === ZIP64_SENTINEL_32 ||
      uncompressedSize === ZIP64_SENTINEL_32 ||
      lfhOffset === ZIP64_SENTINEL_32
    ) {
      throw new EpubError("invalid_format", "ZIP64 Central Directory entries are not supported.");
    }
    if ((flags & ENCRYPTED_FLAGS_MASK) !== 0) {
      throw new EpubError("invalid_format", "ZIP-encrypted EPUB entries are not supported.");
    }
    if (
      (versionMadeBy >> 8) === UNIX_OS &&
      ((externalAttrs >>> 16) & S_IFMT) === S_IFLNK
    ) {
      throw new EpubError("invalid_format", "Symbolic links inside ZIP archives are rejected.");
    }

    let rawName: string;
    try {
      rawName = nameDecoder.decode(cdBytes.subarray(cursor + 46, cursor + 46 + nameLen));
    } catch {
      throw new EpubError("invalid_format", "Non-UTF-8 filename in ZIP Central Directory.");
    }

    const normalized = normalizeArchivePath(rawName, {
      compressedSize,
      uncompressedSize,
      compressionMethod,
    });
    if (normalized !== null) {
      if (entries.has(normalized)) {
        throw new EpubError("invalid_format", `Duplicate ZIP entry path: ${normalized}`);
      }
      const entry: ZipEntry = {
        path: normalized,
        compressionMethod,
        flags,
        compressedSize,
        uncompressedSize,
        lfhOffset,
      };
      entries.set(normalized, entry);
      allEntries.push(entry);
    }

    cursor = recordEnd;
  }

  if (cursor !== cdBytes.byteLength) {
    throw new EpubError("invalid_format", "Central Directory trailing bytes mismatch.");
  }
  return { entries, allEntries };
}

/** Opens an EPUB ZIP archive, validating EOCD and Central Directory upfront. */
export async function openZip(
  reader: RandomAccessReader,
  cancelOpts?: { signal?: AbortSignal; isCancelled?: () => boolean },
): Promise<ZipArchive> {
  throwIfCancelled(cancelOpts);
  const eocd = await readEocd(reader);
  throwIfCancelled(cancelOpts);
  const cdBytes = await reader.readRange(eocd.cdOffset, eocd.cdSize);
  const { entries, allEntries } = parseCentralDirectory(cdBytes, eocd);

  let cumulativeDecompressed = 0;

  const verifyLfhPayload = async (entry: ZipEntry): Promise<number> => {
    if (entry.lfhOffset + 30 > eocd.cdOffset) {
      throw new EpubError("invalid_format", "Local file header offset exceeds CD offset.");
    }
    const lfh = await reader.readRange(entry.lfhOffset, 30);
    if (lfh.byteLength !== 30) {
      throw new EpubError("invalid_format", "Truncated Local File Header.");
    }
    const lfhView = makeView(lfh);
    if (lfhView.getUint32(0, true) !== LFH_SIGNATURE) {
      throw new EpubError("invalid_format", "Invalid Local File Header signature.");
    }
    const lfhFlags = lfhView.getUint16(6, true);
    const lfhMethod = lfhView.getUint16(8, true);
    if ((lfhFlags & ENCRYPTED_FLAGS_MASK) !== 0) {
      throw new EpubError("invalid_format", "Encrypted Local File Header is not supported.");
    }
    if (lfhMethod !== entry.compressionMethod) {
      throw new EpubError("invalid_format", "LFH compression method disagrees with CD.");
    }
    const lfhNameLen = lfhView.getUint16(26, true);
    const lfhExtraLen = lfhView.getUint16(28, true);
    const payloadStart = entry.lfhOffset + 30 + lfhNameLen + lfhExtraLen;
    if (payloadStart + entry.compressedSize > eocd.cdOffset) {
      throw new EpubError("invalid_format", "ZIP entry payload overlaps Central Directory.");
    }
    if (entry.compressionMethod === 0 && entry.compressedSize !== entry.uncompressedSize) {
      throw new EpubError("invalid_format", "Stored ZIP entry size mismatch.");
    }
    return payloadStart;
  };

  const countOutputBytes = (
    chunkLen: number,
    entryOutBytes: number,
    maxEntryBytes: number,
    declaredUncompressed: number,
  ): number => {
    const nextEntryOut = entryOutBytes + chunkLen;
    cumulativeDecompressed += chunkLen;
    if (
      nextEntryOut > maxEntryBytes ||
      cumulativeDecompressed > MAX_TOTAL_UNCOMPRESSED_BYTES
    ) {
      throw new EpubError("limit_exceeded", "EPUB decompressed content limit exceeded.");
    }
    if (nextEntryOut > declaredUncompressed) {
      throw new EpubError("invalid_format", "Decompressed ZIP entry exceeds declared size.");
    }
    return nextEntryOut;
  };

  const streamStoredEntry = async (
    entry: ZipEntry,
    payloadStart: number,
    maxEntryBytes: number,
    decoder: TextDecoder,
    onChunk: (text: string) => void,
    opts?: { signal?: AbortSignal; isCancelled?: () => boolean },
  ): Promise<void> => {
    let offset = payloadStart;
    let remaining = entry.compressedSize;
    let entryOut = 0;
    let chunksSinceYield = 0;

    while (remaining > 0) {
      throwIfCancelled(opts);
      const len = Math.min(STREAM_CHUNK_BYTES, remaining);
      const bytes = await reader.readRange(offset, len);
      throwIfCancelled(opts);
      entryOut = countOutputBytes(bytes.byteLength, entryOut, maxEntryBytes, entry.uncompressedSize);
      try {
        const text = decoder.decode(bytes, { stream: true });
        if (text) onChunk(text);
      } catch {
        throw new EpubError("invalid_format", `Invalid UTF-8 in ${entry.path}`);
      }
      offset += len;
      remaining -= len;
      chunksSinceYield += 1;
      if (chunksSinceYield >= 4) {
        chunksSinceYield = 0;
        await Promise.resolve();
      }
    }

    try {
      const tail = decoder.decode();
      if (tail) onChunk(tail);
    } catch {
      throw new EpubError("invalid_format", `Invalid UTF-8 in ${entry.path}`);
    }
  };

  const streamDeflateEntry = async (
    entry: ZipEntry,
    payloadStart: number,
    maxEntryBytes: number,
    decoder: TextDecoder,
    onChunk: (text: string) => void,
    opts?: { signal?: AbortSignal; isCancelled?: () => boolean },
  ): Promise<void> => {
    if (typeof DecompressionStream !== "function") {
      throw new EpubError("unsupported_encoding", "DecompressionStream API is unavailable.");
    }

    let ds: DecompressionStream;
    try {
      ds = new DecompressionStream("deflate-raw");
    } catch {
      throw new EpubError("unsupported_encoding", "deflate-raw decompression is unsupported.");
    }

    let offset = payloadStart;
    let remaining = entry.compressedSize;
    const sourceStream = new ReadableStream<Uint8Array>({
      async pull(controller) {
        if (opts?.signal?.aborted || opts?.isCancelled?.()) {
          controller.error(new EpubError("cancelled", "EPUB parsing cancelled."));
          return;
        }
        if (remaining <= 0) {
          controller.close();
          return;
        }
        const len = Math.min(STREAM_CHUNK_BYTES, remaining);
        const chunk = await reader.readRange(offset, len);
        offset += len;
        remaining -= len;
        // Copy out of shared ArrayBuffer views cleanly before queuing.
        controller.enqueue(Uint8Array.from(chunk));
      },
    });

    const decompressedStream = sourceStream.pipeThrough(
      ds as unknown as ReadableWritablePair<Uint8Array, Uint8Array>,
    );
    const outReader = decompressedStream.getReader();
    let entryOut = 0;

    try {
      while (true) {
        throwIfCancelled(opts);
        let result: ReadableStreamReadResult<Uint8Array>;
        try {
          result = await outReader.read();
        } catch (err) {
          throwIfCancelled(opts);
          if (err instanceof EpubError) throw err;
          throw new EpubError("invalid_format", `Corrupt DEFLATE stream in ${entry.path}`);
        }
        if (result.done) break;
        const val = result.value;
        entryOut = countOutputBytes(val.byteLength, entryOut, maxEntryBytes, entry.uncompressedSize);
        try {
          const text = decoder.decode(val, { stream: true });
          if (text) onChunk(text);
        } catch {
          throw new EpubError("invalid_format", `Invalid UTF-8 in ${entry.path}`);
        }
      }
      if (entryOut !== entry.uncompressedSize) {
        throw new EpubError("invalid_format", `Truncated DEFLATE stream in ${entry.path}`);
      }
      try {
        const tail = decoder.decode();
        if (tail) onChunk(tail);
      } catch {
        throw new EpubError("invalid_format", `Invalid UTF-8 in ${entry.path}`);
      }
    } finally {
      await outReader.cancel().catch(() => {});
    }
  };

  const readEntryTextStream: ZipArchive["readEntryTextStream"] = async (
    path,
    maxEntryBytes,
    onChunk,
    opts,
  ) => {
    const entry = entries.get(path);
    if (!entry) {
      throw new EpubError("invalid_format", `Missing required EPUB entry: ${path}`);
    }
    if (entry.compressionMethod !== 0 && entry.compressionMethod !== 8) {
      throw new EpubError(
        "unsupported_encoding",
        `Unsupported ZIP compression method ${entry.compressionMethod} in ${path}`,
      );
    }
    if (entry.uncompressedSize > maxEntryBytes) {
      throw new EpubError("limit_exceeded", `EPUB entry ${path} exceeds size limit.`);
    }

    const payloadStart = await verifyLfhPayload(entry);
    const decoder = new TextDecoder("utf-8", { fatal: true });

    if (entry.compressionMethod === 0) {
      await streamStoredEntry(entry, payloadStart, maxEntryBytes, decoder, onChunk, opts);
      return;
    }
    await streamDeflateEntry(entry, payloadStart, maxEntryBytes, decoder, onChunk, opts);
  };

  const readEntryText: ZipArchive["readEntryText"] = async (
    path,
    maxEntryBytes,
    opts,
  ) => {
    const parts: string[] = [];
    await readEntryTextStream(path, maxEntryBytes, (chunk) => {
      parts.push(chunk);
    }, opts);
    return parts.join("");
  };

  return {
    readEntryTextStream,
    readEntryText,
    getEntry(path: string): ZipEntry | undefined {
      return entries.get(path);
    },
    findExactCaseInsensitive(targetLowerPath: string): ZipEntry | undefined {
      let matched: ZipEntry | undefined;
      for (const entry of allEntries) {
        if (entry.path.toLowerCase() === targetLowerPath) {
          if (matched) {
            throw new EpubError("invalid_format", `Ambiguous ZIP entry matching ${targetLowerPath}`);
          }
          matched = entry;
        }
      }
      return matched;
    },
  };
}

/**
 * Parses `META-INF/encryption.xml` strictly (fail-closed on malformed XML,
 * nested EncryptedData, multiple EncryptionMethods, or non-font-obfuscation DRM).
 */
export async function parseEncryptionXml(
  zip: ZipArchive,
  cancelOpts?: { signal?: AbortSignal; isCancelled?: () => boolean },
): Promise<Set<string>> {
  const encEntry = zip.findExactCaseInsensitive("meta-inf/encryption.xml");
  if (!encEntry) {
    return new Set<string>();
  }
  const xmlText = await zip.readEntryText(encEntry.path, MAX_ENCRYPTION_XML_BYTES, cancelOpts);
  const encryptedPaths = new Set<string>();

  const tagStack: string[] = [];
  let sawRoot = false;
  let rootClosed = false;
  let encryptedDataCount = 0;
  let insideEncryptedData = false;
  let methodCountInItem = 0;
  let algorithmOk = false;
  let cipherUriInItem: string | null = null;
  let parseFailure: string | null = null;

  const fail = (reason: string): void => {
    if (!parseFailure) parseFailure = reason;
  };

  const parser = new Parser(
    {
      onopentag(rawName, attrs) {
        if (parseFailure) return;
        const name = localTagName(rawName);
        if (rootClosed) {
          fail("Trailing root elements in encryption.xml.");
          return;
        }
        if (!sawRoot) {
          sawRoot = true;
          if (name !== "encryption") {
            fail("Unexpected root tag in encryption.xml.");
            return;
          }
        }
        tagStack.push(name);

        if (name === "encrypteddata") {
          if (insideEncryptedData) {
            fail("Nested EncryptedData in encryption.xml.");
            return;
          }
          insideEncryptedData = true;
          encryptedDataCount += 1;
          methodCountInItem = 0;
          algorithmOk = false;
          cipherUriInItem = null;
          return;
        }

        if (!insideEncryptedData) return;

        if (name === "encryptionmethod") {
          methodCountInItem += 1;
          if (methodCountInItem > 1) {
            fail("Multiple EncryptionMethod elements inside EncryptedData.");
            return;
          }
          const alg = attrs.Algorithm ?? attrs.algorithm ?? "";
          if (!ALLOWED_FONT_OBFUSCATION_ALGORITHMS.has(alg)) {
            fail(`Unsupported or DRM EncryptionMethod algorithm: ${alg}`);
            return;
          }
          algorithmOk = true;
        } else if (name === "cipherreference") {
          const uri = attrs.URI ?? attrs.uri ?? "";
          if (!uri) {
            fail("Missing CipherReference URI in encryption.xml.");
            return;
          }
          try {
            cipherUriInItem = resolveArchiveUri("", uri);
          } catch (err) {
            fail(err instanceof Error ? err.message : "Invalid CipherReference URI.");
          }
        }
      },
      onclosetag(rawName) {
        if (parseFailure) return;
        const name = localTagName(rawName);
        const expected = tagStack.pop();
        if (expected !== name) {
          fail(`Mismatched XML tag in encryption.xml: ${name}`);
          return;
        }
        if (name === "encrypteddata" && insideEncryptedData) {
          if (!algorithmOk || !cipherUriInItem) {
            fail("Incomplete EncryptedData entry in encryption.xml.");
            return;
          }
          encryptedPaths.add(cipherUriInItem);
          insideEncryptedData = false;
        }
        if (tagStack.length === 0 && sawRoot) {
          rootClosed = true;
        }
      },
      onerror(err) {
        fail(err.message || "Malformed encryption.xml");
      },
    },
    { xmlMode: true, decodeEntities: true },
  );

  parser.write(xmlText);
  parser.end();

  if (parseFailure || !sawRoot || !rootClosed || tagStack.length !== 0 || encryptedDataCount === 0) {
    throw new EpubError(
      "invalid_format",
      parseFailure ?? "Malformed or empty META-INF/encryption.xml",
    );
  }
  return encryptedPaths;
}
