import {
  EpubError,
  type EpubRole,
  type EpubTocNode,
  type EpubUnit,
  MAX_METADATA_CODE_POINTS,
  createArrayBufferReader,
  createBlobReader,
  normalizeSlug,
  parseEpub,
  truncateCodePoints,
} from "./epub/index.js";

const DEFAULT_PLUGIN_ID = "epub";
const PARSER_VERSION = 1;
const SCHEMA_VERSION = 1;
const MAX_DOCUMENT_JSON_BYTES = 1_048_576;

export type DocumentRole = "frontmatter" | "bodymatter" | "backmatter";

export type DocumentRun = { kind: "text"; text: string };

export type DocumentBlock =
  | { blockId: string; kind: "prose"; runs: DocumentRun[] }
  | { blockId: string; kind: "poetry"; lines: DocumentRun[][] }
  | { blockId: string; kind: "heading"; level: 1 | 2 | 3 | 4 | 5 | 6; runs: DocumentRun[] }
  | { blockId: string; kind: "divider" };

export interface LongMorseDocument {
  schemaVersion: number;
  pluginId: string;
  unitId: string;
  parserVersion: number;
  language: string;
  title: string;
  role: DocumentRole;
  blocks: DocumentBlock[];
  warnings: string[];
}

export interface CatalogTreeNode {
  nodeId: string;
  kind: "group" | "unit";
  title: string;
  workId?: string;
  workTitle?: string;
  unitId?: string;
  role?: DocumentRole;
  language?: string;
  byteSizeEstimate?: number;
  children?: CatalogTreeNode[];
}

export type WorkerErrorCode =
  | "invalid_format"
  | "limit_exceeded"
  | "cancelled"
  | "unsupported_encoding"
  | "internal_error";

export type ClientToWorkerMessage =
  | {
      type: "parseStream";
      importId: string;
      pluginId: string;
      contentType: string;
      buffer: ArrayBuffer;
      metadata: {
        workId?: string;
        workTitle?: string;
        unitId?: string;
        pluginRef?: string;
        language?: string;
      };
    }
  | {
      type: "parseLocalFile";
      importId: string;
      pluginId: string;
      file: File;
      extension: string;
      metadata?: { language?: string };
    }
  | {
      type: "emitAck";
      importId: string;
      unitId: string;
    }
  | {
      type: "cancelImport";
      importId: string;
    };

export type WorkerToClientMessage =
  | {
      type: "emitDocument";
      importId: string;
      document: LongMorseDocument;
    }
  | {
      type: "parseComplete";
      importId: string;
      catalogTree: CatalogTreeNode[];
    }
  | {
      type: "parseError";
      importId: string;
      code: WorkerErrorCode;
      message: string;
    };

interface ImportSession {
  importId: string;
  state: "active" | "cancelled" | "done";
  abortController: AbortController;
  pendingAck: {
    unitId: string;
    resolve: () => void;
    reject: (err: Error) => void;
  } | null;
}

const jsonEncoder = new TextEncoder();

function buildUnitId(workIdPrefix: string, unit: EpubUnit): string {
  const spineIdxPadded = String(unit.spineIndex + 1).padStart(4, "0");
  const slug = normalizeSlug(unit.unitSlug, "section", 64);
  const partSuffix =
    unit.partCount && unit.partCount > 1 && unit.partIndex
      ? `-part-${unit.partIndex}`
      : "";
  return `${workIdPrefix}/u-${spineIdxPadded}-${slug}${partSuffix}`;
}

function toLongMorseDocument(
  pluginId: string,
  workIdPrefix: string,
  unit: EpubUnit,
): LongMorseDocument {
  const unitId = buildUnitId(workIdPrefix, unit);
  const title = truncateCodePoints(unit.title.trim(), MAX_METADATA_CODE_POINTS) || "Section";
  const blocks: DocumentBlock[] = unit.blocks.map((blk, idx) => {
    const blockId = `b-${String(idx + 1).padStart(4, "0")}`;
    if (blk.kind === "divider") {
      return { blockId, kind: "divider" };
    }
    if (blk.kind === "heading") {
      return { blockId, kind: "heading", level: blk.level, runs: blk.runs };
    }
    if (blk.kind === "poetry") {
      return { blockId, kind: "poetry", lines: blk.lines };
    }
    return { blockId, kind: "prose", runs: blk.runs };
  });

  return {
    schemaVersion: SCHEMA_VERSION,
    pluginId,
    unitId,
    parserVersion: PARSER_VERSION,
    language: unit.language,
    title,
    role: unit.role,
    blocks,
    warnings: unit.warnings,
  };
}

function collectLeafUnitsIteratively(rootNodes: readonly EpubTocNode[]): EpubTocNode[] {
  const units: EpubTocNode[] = [];
  const stack: Array<{ nodes: readonly EpubTocNode[]; idx: number }> = [
    { nodes: rootNodes, idx: 0 },
  ];
  while (stack.length > 0) {
    const frame = stack[stack.length - 1];
    if (frame.idx >= frame.nodes.length) {
      stack.pop();
      continue;
    }
    const n = frame.nodes[frame.idx];
    frame.idx += 1;
    if (n.kind === "unit") {
      units.push(n);
    } else if (n.children && n.children.length > 0) {
      stack.push({ nodes: n.children, idx: 0 });
    }
  }
  return units;
}

function makeUnitCatalogNode(
  node: EpubTocNode,
  workIdPrefix: string,
  workIdProp: string | undefined,
  workTitle: string,
): CatalogTreeNode {
  const spineIdxPadded = String((node.spineIndex ?? 0) + 1).padStart(4, "0");
  const slug = normalizeSlug(node.unitSlug ?? node.title, "section", 64);
  const partSuffix =
    node.partCount && node.partCount > 1 && node.partIndex
      ? `-part-${node.partIndex}`
      : "";
  const unitId = `${workIdPrefix}/u-${spineIdxPadded}-${slug}${partSuffix}`;
  const out: CatalogTreeNode = {
    nodeId: unitId,
    kind: "unit",
    title: truncateCodePoints(node.title.trim(), MAX_METADATA_CODE_POINTS) || "Section",
    workTitle,
    unitId,
    role: node.role ?? "bodymatter",
    ...(node.language ? { language: node.language } : {}),
    ...(node.byteSizeEstimate !== undefined
      ? { byteSizeEstimate: node.byteSizeEstimate }
      : {}),
  };
  if (workIdProp !== undefined) {
    out.workId = workIdProp;
  }
  return out;
}

function makeGroupCatalogNode(
  groupIdx: number,
  title: string,
  children: CatalogTreeNode[],
  workIdPrefix: string,
  workIdProp: string | undefined,
  workTitle: string,
): CatalogTreeNode {
  const groupIdxPadded = String(groupIdx).padStart(4, "0");
  const slug = normalizeSlug(title, "group", 64);
  let byteSum = 0;
  let hasBytes = false;
  for (const child of children) {
    if (child.byteSizeEstimate !== undefined) {
      byteSum += child.byteSizeEstimate;
      hasBytes = true;
    }
  }
  const out: CatalogTreeNode = {
    nodeId: `${workIdPrefix}/g-${groupIdxPadded}-${slug}`,
    kind: "group",
    title: truncateCodePoints(title.trim(), MAX_METADATA_CODE_POINTS) || "Section",
    workTitle,
    ...(hasBytes ? { byteSizeEstimate: byteSum } : {}),
    children,
  };
  if (workIdProp !== undefined) {
    out.workId = workIdProp;
  }
  return out;
}

/**
 * Converts reconciled raw ToC nodes into LongMorse depth 0/1/2 `CatalogTreeNode[]`,
 * ensuring zero ungrouped units exist alongside groups at depth 2 and omitting `pluginRef`.
 */
export function buildCatalogTree(
  rawToc: readonly EpubTocNode[],
  options: {
    workIdPrefix: string;
    workIdProp?: string;
    workTitle: string;
  },
): CatalogTreeNode[] {
  let topNodes = [...rawToc];
  while (topNodes.length === 1 && topNodes[0].kind === "group") {
    topNodes = [...(topNodes[0].children ?? [])];
  }

  const groupCount = topNodes.filter((n) => n.kind === "group").length;
  if (groupCount < 2) {
    const flatUnits = collectLeafUnitsIteratively(topNodes);
    return flatUnits.map((u) =>
      makeUnitCatalogNode(u, options.workIdPrefix, options.workIdProp, options.workTitle),
    );
  }

  // Depth 2: flatten nested sub-groups into each top-level group and wrap all ungrouped runs.
  const out: CatalogTreeNode[] = [];
  let pendingUnits: EpubTocNode[] = [];
  let groupSeq = 0;

  const flushPendingRun = (isLeading: boolean, isTrailing: boolean): void => {
    if (pendingUnits.length === 0) return;
    const allRoles: EpubRole[] = pendingUnits.map((u) => u.role ?? "bodymatter");
    let groupTitle =
      pendingUnits.length === 1
        ? pendingUnits[0].title
        : "Other Sections";
    if (isLeading && allRoles.every((r) => r === "frontmatter")) {
      groupTitle = "Front Matter";
    } else if (isTrailing && allRoles.every((r) => r === "backmatter")) {
      groupTitle = "Back Matter";
    }
    groupSeq += 1;
    const children = pendingUnits.map((u) =>
      makeUnitCatalogNode(u, options.workIdPrefix, options.workIdProp, options.workTitle),
    );
    out.push(
      makeGroupCatalogNode(
        groupSeq,
        groupTitle,
        children,
        options.workIdPrefix,
        options.workIdProp,
        options.workTitle,
      ),
    );
    pendingUnits = [];
  };

  for (let i = 0; i < topNodes.length; i += 1) {
    const node = topNodes[i];
    if (node.kind === "unit") {
      pendingUnits.push(node);
      continue;
    }

    flushPendingRun(out.length === 0, false);
    const descendantUnits = collectLeafUnitsIteratively(node.children ?? []);
    if (descendantUnits.length === 0) continue;

    groupSeq += 1;
    const children = descendantUnits.map((u) =>
      makeUnitCatalogNode(u, options.workIdPrefix, options.workIdProp, options.workTitle),
    );
    out.push(
      makeGroupCatalogNode(
        groupSeq,
        node.title,
        children,
        options.workIdPrefix,
        options.workIdProp,
        options.workTitle,
      ),
    );
  }

  flushPendingRun(out.length === 0, true);
  return out;
}

function stripEpubExt(fileName: string | undefined): string {
  if (!fileName) return "";
  return truncateCodePoints(
    fileName.replace(/\.epub$/i, "").trim(),
    MAX_METADATA_CODE_POINTS,
  );
}

/**
 * Creates a testable, stateless-safe message dispatcher implementing the LongMorse
 * clientPlugin Web Worker protocol with per-`importId` cancellation isolation.
 */
export function createWorkerHandler(
  postFn: (message: WorkerToClientMessage) => void,
): (message: ClientToWorkerMessage) => Promise<void> {
  const sessions = new Map<string, ImportSession>();

  const finishImport = (
    importId: string,
    terminalMessage: WorkerToClientMessage,
  ): void => {
    const session = sessions.get(importId);
    if (!session || session.state === "done") {
      return;
    }
    session.state = terminalMessage.type === "parseError" && terminalMessage.code === "cancelled"
      ? "cancelled"
      : "done";
    if (session.pendingAck) {
      const waiter = session.pendingAck;
      session.pendingAck = null;
      waiter.reject(new EpubError("cancelled", "Import terminated."));
    }
    session.state = "done";
    postFn(terminalMessage);
  };

  const waitForEmitAck = (session: ImportSession, unitId: string): Promise<void> => {
    if (session.state !== "active") {
      return Promise.reject(new EpubError("cancelled", "EPUB import cancelled."));
    }
    return new Promise<void>((resolve, reject) => {
      session.pendingAck = { unitId, resolve, reject };
    });
  };

  const handleImport = async (
    msg: Extract<ClientToWorkerMessage, { type: "parseStream" | "parseLocalFile" }>,
  ): Promise<void> => {
    const importId = msg.importId;
    const pluginId = msg.pluginId || DEFAULT_PLUGIN_ID;
    const session: ImportSession = {
      importId,
      state: "active",
      abortController: new AbortController(),
      pendingAck: null,
    };
    sessions.set(importId, session);

    try {
      let reader;
      let fileTitleFallback = "";
      let languageHint: string | undefined;
      let workIdProp: string | undefined;
      let streamWorkTitle: string | undefined;

      if (msg.type === "parseStream") {
        const mime = (msg.contentType ?? "").split(";")[0]?.trim().toLowerCase() ?? "";
        if (mime !== "application/epub+zip" && mime !== "application/zip") {
          finishImport(importId, {
            type: "parseError",
            importId,
            code: "invalid_format",
            message: `Unsupported contentType for EPUB stream: ${msg.contentType}`,
          });
          return;
        }
        reader = createArrayBufferReader(msg.buffer);
        workIdProp = msg.metadata?.workId || undefined;
        streamWorkTitle = msg.metadata?.workTitle?.trim() || undefined;
        languageHint = msg.metadata?.language;
      } else {
        const extTarget = (msg.extension || msg.file?.name || "").trim().toLowerCase();
        if (!msg.file || msg.file.size <= 0 || !extTarget.endsWith(".epub")) {
          finishImport(importId, {
            type: "parseError",
            importId,
            code: "invalid_format",
            message: "Expected a non-empty .epub file.",
          });
          return;
        }
        reader = createBlobReader(msg.file);
        fileTitleFallback = stripEpubExt(msg.file.name);
        languageHint = msg.metadata?.language;
      }

      const workIdPrefix = workIdProp || `local:${importId}`;

      const result = await parseEpub(reader, {
        languageHint,
        fileNameHint: msg.type === "parseLocalFile" ? msg.file.name : undefined,
        signal: session.abortController.signal,
        isCancelled: () => session.state !== "active",
        measureUnitBytes: (unit) => {
          const doc = toLongMorseDocument(pluginId, workIdPrefix, unit);
          return jsonEncoder.encode(JSON.stringify(doc)).byteLength;
        },
        onUnit: async (unit) => {
          if (session.state !== "active") {
            throw new EpubError("cancelled", "EPUB import cancelled.");
          }
          const doc = toLongMorseDocument(pluginId, workIdPrefix, unit);
          const encodedBytes = jsonEncoder.encode(JSON.stringify(doc)).byteLength;
          if (encodedBytes > MAX_DOCUMENT_JSON_BYTES) {
            throw new EpubError("limit_exceeded", `Document ${doc.unitId} exceeded 1 MiB JSON cap.`);
          }
          if (session.state !== "active") {
            throw new EpubError("cancelled", "EPUB import cancelled.");
          }
          postFn({ type: "emitDocument", importId, document: doc });
          await waitForEmitAck(session, doc.unitId);
        },
      });

      if (session.state !== "active") {
        finishImport(importId, {
          type: "parseError",
          importId,
          code: "cancelled",
          message: "EPUB import cancelled.",
        });
        return;
      }

      const workTitle =
        truncateCodePoints(
          streamWorkTitle || result.title || fileTitleFallback || "EPUB Book",
          MAX_METADATA_CODE_POINTS,
        ) || "EPUB Book";

      const catalogTree = buildCatalogTree(result.tocTree, {
        workIdPrefix,
        workIdProp,
        workTitle,
      });

      finishImport(importId, {
        type: "parseComplete",
        importId,
        catalogTree,
      });
    } catch (err) {
      if (err instanceof EpubError) {
        finishImport(importId, {
          type: "parseError",
          importId,
          code: err.code,
          message: err.message,
        });
        return;
      }
      if (session.state !== "active") {
        finishImport(importId, {
          type: "parseError",
          importId,
          code: "cancelled",
          message: "EPUB import cancelled.",
        });
        return;
      }
      finishImport(importId, {
        type: "parseError",
        importId,
        code: "internal_error",
        message: err instanceof Error ? err.message : "Unexpected EPUB worker failure.",
      });
    } finally {
      sessions.delete(importId);
    }
  };

  return async (msg: ClientToWorkerMessage): Promise<void> => {
    if (!msg || typeof msg !== "object") return;

    if (msg.type === "emitAck") {
      const session = sessions.get(msg.importId);
      if (session?.pendingAck && session.pendingAck.unitId === msg.unitId) {
        const waiter = session.pendingAck;
        session.pendingAck = null;
        waiter.resolve();
      }
      return;
    }

    if (msg.type === "cancelImport") {
      const session = sessions.get(msg.importId);
      if (!session || session.state !== "active") {
        return;
      }
      session.state = "cancelled";
      session.abortController.abort();
      finishImport(msg.importId, {
        type: "parseError",
        importId: msg.importId,
        code: "cancelled",
        message: "EPUB import cancelled.",
      });
      return;
    }

    if (msg.type === "parseStream" || msg.type === "parseLocalFile") {
      await handleImport(msg);
    }
  };
}

if (typeof self !== "undefined" && typeof self.addEventListener === "function") {
  const dispatch = createWorkerHandler((msg) => {
    self.postMessage(msg);
  });
  self.addEventListener("message", (event: MessageEvent<ClientToWorkerMessage>) => {
    void dispatch(event.data);
  });
}
