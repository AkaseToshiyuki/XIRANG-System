import { childOf, type Directory, type FileAccess, type FileEntry } from "./file-browser";

import type { DownloadSink } from "./save-download";

type Result = { maxWriteBytes?: number; entries?: FileEntry[]; done?: boolean; data?: string; writable?: boolean; error?: string };
type Reply = { id?: number; result?: Result; error?: string };
type Request = { op: string; path?: string; to?: string; data?: string; size?: number };

// Each negotiated lane owns a separate helper. Older servers share one queue.
export class TerminalFiles implements FileAccess {
  private sequence = 0;
  private tails: Promise<unknown>[] = [Promise.resolve(), Promise.resolve()];
  private transferLane = 0;
  private window = 1;
  private closed = false;
  private pending = new Map<number, (reply: Reply) => void>();
  constructor(private socket: WebSocket) {}
  configure(lanes?: number, window?: number) {
    if (lanes === 2 && window && Number.isSafeInteger(window) && window > 0) {
      this.transferLane = 1;
      this.window = Math.min(window, 8);
    }
  }
  reply(message: Reply) {
    if (message.id !== undefined) this.pending.get(message.id)?.(message);
  }
  close() {
    this.closed = true;
    for (const finish of this.pending.values()) finish({ error: "file_channel_unavailable" });
  }
  private command(request: Request, lane = 0): Promise<Result> {
    if (this.closed || this.socket.readyState !== WebSocket.OPEN) return Promise.reject(new Error("file_channel_unavailable"));
    const id = ++this.sequence;
    return new Promise((resolve, reject) => {
      const finish = (reply: Reply) => {
        window.clearTimeout(timer);
        this.pending.delete(id);
        const error = reply.error || reply.result?.error;
        if (error || !reply.result) reject(new Error(error || "file_channel_unavailable"));
        else resolve(reply.result);
      };
      const timer = window.setTimeout(() => finish({ error: "file_operation_timeout" }), 120000);
      this.pending.set(id, finish);
      try { this.socket.send(JSON.stringify({ type: "files", id, lane, request })); }
      catch { finish({ error: "file_channel_unavailable" }); }
    });
  }
  private queue<T>(fn: () => Promise<T>, lane = 0): Promise<T> {
    const result = this.tails[lane].then(fn);
    this.tails[lane] = result.catch(() => {});
    return result;
  }
  list(path: string, onPage?: (batch: Directory) => void, signal?: AbortSignal): Promise<Directory> {
    return this.queue(async () => {
      signal?.throwIfAborted();
      let page = await this.command({ op: "list", path });
      const entries: FileEntry[] = [];
      for (;;) {
        if (signal?.aborted) {
          if (!page.done) await this.command({ op: "abort" });
          signal.throwIfAborted();
        }
        const batch = (page.entries || []).map(e => ({ ...e, path: childOf(path, e.name), owner: "", ownedByUser: !!page.writable, protected: !!e.protected || !page.writable }));
        entries.push(...batch);
        onPage?.({ entries: batch, writable: !!page.writable });
        if (page.done) return { entries, writable: !!page.writable };
        page = await this.command({ op: "next" });
      }
    });
  }
  download(path: string, archive: boolean, write: DownloadSink, signal: AbortSignal) {
    const lane = this.transferLane;
    return this.queue(async () => {
      signal.throwIfAborted();
      const size = 256 * 1024;
      try {
        let page = await this.command({ op: archive ? "archive" : "open", path, size }, lane);
        for (;;) {
          signal.throwIfAborted();
          if (page.data) await write(decodeChunk(page.data));
          if (page.done) return;
          page = await this.command({ op: "read", size }, lane);
        }
      } catch (error) {
        await this.command({ op: "abort" }, lane).catch(() => {});
        throw error;
      }
    }, lane);
  }
  upload(path: string, file: File, onProgress?: (loaded: number) => void, signal?: AbortSignal) {
    const lane = this.transferLane;
    return this.queue(async () => {
      signal?.throwIfAborted();
      const started = await this.command({ op: "upload", path, size: file.size }, lane);
      const limit = started.maxWriteBytes;
      const chunk = limit && Number.isSafeInteger(limit) && limit > 0 ? Math.min(limit, 45 * 1024) : 24 * 1024;
      try {
        if (!file.size) onProgress?.(0);
        for (let start = 0; start < file.size;) {
          signal?.throwIfAborted();
          const block = new Uint8Array(await file.slice(start, start + chunk * this.window).arrayBuffer());
          const pending = [];
          for (let offset = 0; offset < block.length; offset += chunk) {
            const bytes = block.subarray(offset, offset + chunk);
            pending.push(this.command({ op: "write", data: btoa(String.fromCharCode(...bytes)) }, lane));
          }
          // Every previous write must settle before abort or commit reaches this helper.
          const results = await Promise.allSettled(pending);
          for (const result of results) if (result.status === "rejected") throw result.reason;
          start += block.length;
          onProgress?.(start);
        }
        signal?.throwIfAborted();
        await this.command({ op: "commit" }, lane);
      } catch (error) { await this.command({ op: "abort" }, lane).catch(() => {}); throw error; }
    }, lane);
  }
  private change(op: string, path: string, to?: string) {
    return this.queue(async () => { await this.command({ op, path, to }); });
  }
  mkdir(path: string) { return this.change("mkdir", path); }
  remove(path: string) { return this.change("delete", path); }
  move(path: string, to: string) { return this.change("move", path, to); }
  copy(path: string, to: string) { return this.change("copy", path, to); }
}

function decodeChunk(data: string): Uint8Array {
  const native = Uint8Array as typeof Uint8Array & { fromBase64?: (s: string) => Uint8Array };
  if (native.fromBase64) return native.fromBase64(data);
  const raw = atob(data);
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) bytes[i] = raw.charCodeAt(i);
  return bytes;
}
