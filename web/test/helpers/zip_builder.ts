import { deflateRawSync } from "node:zlib";

export interface ZipBuildEntry {
  name: string;
  data?: Uint8Array | string;
  compressionMethod?: number; // 0 = stored, 8 = deflate, etc.
  flags?: number;
  versionMadeBy?: number;
  externalAttrs?: number;
  overrideUncompressedSize?: number;
  overrideCompressedSize?: number;
  lfhFlags?: number;
  lfhMethod?: number;
  dataDescriptor?: boolean;
}

const encoder = new TextEncoder();

export function buildZip(entries: ZipBuildEntry[], opts?: { comment?: Uint8Array }): Uint8Array {
  const localParts: Uint8Array[] = [];
  const cdParts: Uint8Array[] = [];
  let offset = 0;

  for (const entry of entries) {
    const rawBytes =
      typeof entry.data === "string"
        ? encoder.encode(entry.data)
        : (entry.data ?? new Uint8Array(0));
    const method = entry.compressionMethod ?? 8;
    const payload = method === 8 ? new Uint8Array(deflateRawSync(rawBytes)) : rawBytes;
    const nameBytes = encoder.encode(entry.name);
    const cdFlags = (entry.flags ?? 0) | (entry.dataDescriptor ? 0x0008 : 0);
    const lfhFlags = (entry.lfhFlags ?? cdFlags);
    const lfhMethod = entry.lfhMethod ?? method;

    const lfh = new Uint8Array(30 + nameBytes.byteLength);
    const lfhView = new DataView(lfh.buffer);
    lfhView.setUint32(0, 0x04034b50, true);
    lfhView.setUint16(4, 20, true);
    lfhView.setUint16(6, lfhFlags, true);
    lfhView.setUint16(8, lfhMethod, true);
    lfhView.setUint32(18, entry.dataDescriptor ? 0 : payload.byteLength, true);
    lfhView.setUint32(22, entry.dataDescriptor ? 0 : rawBytes.byteLength, true);
    lfhView.setUint16(26, nameBytes.byteLength, true);
    lfh.set(nameBytes, 30);

    const ddBytes = entry.dataDescriptor ? new Uint8Array(16) : new Uint8Array(0);
    if (entry.dataDescriptor) {
      const ddView = new DataView(ddBytes.buffer);
      ddView.setUint32(0, 0x08074b50, true);
      ddView.setUint32(8, payload.byteLength, true);
      ddView.setUint32(12, rawBytes.byteLength, true);
    }

    const cd = new Uint8Array(46 + nameBytes.byteLength);
    const cdView = new DataView(cd.buffer);
    cdView.setUint32(0, 0x02014b50, true);
    cdView.setUint16(4, entry.versionMadeBy ?? 20, true);
    cdView.setUint16(6, 20, true);
    cdView.setUint16(8, cdFlags, true);
    cdView.setUint16(10, method, true);
    cdView.setUint32(
      20,
      entry.overrideCompressedSize ?? payload.byteLength,
      true,
    );
    cdView.setUint32(
      24,
      entry.overrideUncompressedSize ?? rawBytes.byteLength,
      true,
    );
    cdView.setUint16(28, nameBytes.byteLength, true);
    cdView.setUint32(38, entry.externalAttrs ?? 0, true);
    cdView.setUint32(42, offset, true);
    cd.set(nameBytes, 46);

    localParts.push(lfh, payload, ddBytes);
    cdParts.push(cd);
    offset += lfh.byteLength + payload.byteLength + ddBytes.byteLength;
  }

  const cdOffset = offset;
  let cdSize = 0;
  for (const part of cdParts) cdSize += part.byteLength;

  const comment = opts?.comment ?? new Uint8Array(0);
  const eocd = new Uint8Array(22 + comment.byteLength);
  const eocdView = new DataView(eocd.buffer);
  eocdView.setUint32(0, 0x06054b50, true);
  eocdView.setUint16(8, entries.length, true);
  eocdView.setUint16(10, entries.length, true);
  eocdView.setUint32(12, cdSize, true);
  eocdView.setUint32(16, cdOffset, true);
  eocdView.setUint16(20, comment.byteLength, true);
  eocd.set(comment, 22);

  const total = cdOffset + cdSize + eocd.byteLength;
  const out = new Uint8Array(total);
  let pos = 0;
  for (const p of [...localParts, ...cdParts, eocd]) {
    out.set(p, pos);
    pos += p.byteLength;
  }
  return out;
}

export function buildMinimalEpub(entries: ZipBuildEntry[]): Uint8Array {
  return buildZip([
    { name: "mimetype", data: "application/epub+zip", compressionMethod: 0 },
    ...entries,
  ]);
}
