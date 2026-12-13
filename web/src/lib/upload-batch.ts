import { childOf, validName, type FileAccess } from "./file-browser";

export type UploadState = {
  phase: "preparing" | "sending" | "confirming" | "done" | "failed" | "canceled";
  loaded: number;
  total: number;
  name?: string;
  completed?: number;
  count?: number;
};

export type UploadEntry = { path: string; file?: File };

// Capture drop handles during the drop event. Enumerate their metadata before
// transferring so the batch has one stable total, including multi-page folders.
export async function droppedEntries(items: (FileSystemEntry | File)[]): Promise<UploadEntry[]> {
  const entries: UploadEntry[] = [];
  async function visit(item: FileSystemEntry | File, parent: string) {
    const path = childOf(parent, item.name);
    if (!validName(item.name)) throw new Error("invalid_name");
    if (item instanceof File) {
      entries.push({ path, file: item });
    } else if (item.isDirectory) {
      entries.push({ path });
      const reader = (item as FileSystemDirectoryEntry).createReader();
      for (;;) {
        const children = await new Promise<FileSystemEntry[]>((resolve, reject) => reader.readEntries(resolve, reject));
        if (!children.length) break;
        for (const child of children) await visit(child, path);
      }
    } else {
      const file = await new Promise<File>((resolve, reject) => (item as FileSystemFileEntry).file(resolve, reject));
      entries.push({ path, file });
    }
  }
  for (const item of items) await visit(item, "");
  return entries;
}

export async function uploadBatch(access: FileAccess, destination: string, entries: UploadEntry[], report: (value: UploadState) => void, signal?: AbortSignal) {
  const progress: UploadState = { phase: "sending", loaded: 0, total: 0, count: 0, completed: 0 };
  let count = 0;
  for (const { path, file } of entries) {
    if (!path.split("/").every(validName)) throw new Error("invalid_name");
    if (file) { progress.total += file.size; count++; }
  }
  progress.count = count;
  const made = new Set<string>();
  let confirmedBytes = 0;
  let completed = 0;
  const show = () => report({ ...progress });
  for (const { path, file } of entries) {
    signal?.throwIfAborted();
    progress.name = path;
    progress.phase = file ? "sending" : "preparing";
    progress.completed = completed;
    show();
    const parts = path.split("/");
    let parent = destination;
    for (const part of file ? parts.slice(0, -1) : parts) {
      parent = childOf(parent, part);
      if (!made.has(parent)) { await access.mkdir(parent); made.add(parent); }
    }
    if (!file) continue;
    await access.upload(childOf(destination, path), file, loaded => {
      progress.loaded = confirmedBytes + Math.min(loaded, file.size);
      const sent = loaded >= file.size;
      progress.phase = sent ? "confirming" : "sending";
      show();
    }, signal);
    confirmedBytes += file.size;
    progress.loaded = confirmedBytes;
    completed++;
  }
  report({ ...progress, phase: "done", completed, name: undefined });
}
