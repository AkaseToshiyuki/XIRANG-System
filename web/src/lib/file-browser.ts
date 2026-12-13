import type { DownloadSink } from "./save-download";
import type { SharedFile } from "../api/contracts";
import { copySharedFile, createSharedDirectory, deleteSharedFile, downloadSharedFile, streamSharedFiles, renameSharedFile, uploadSharedFile } from "../api/client";

export type FileEntry = SharedFile & { protected?: boolean };
export type Directory = { entries: FileEntry[]; writable: boolean; publicFolderCreation?: boolean };
export interface FileAccess {
  readOnly?: boolean;
  list(path: string, page?: (batch: Directory) => void, signal?: AbortSignal): Promise<Directory>;
  mkdir(path: string): Promise<void>;
  upload(path: string, file: File, onProgress?: (loaded: number) => void, signal?: AbortSignal): Promise<void>;
  download(path: string, archive: boolean, write: DownloadSink, signal: AbortSignal): Promise<void>;
  move(path: string, to: string): Promise<void>;
  copy(path: string, to: string, directory?: boolean): Promise<void>;
  remove(path: string): Promise<void>;
}
export function parentOf(path: string) { return path.slice(0, Math.max(0, path.lastIndexOf("/"))); }
export function childOf(path: string, name: string) { return path ? path + "/" + name : name; }
export function validName(name: string) { return !!name && name !== "." && name !== ".." && !/[\/\u0000]/.test(name); }

export function sharedDirectoryAccess(id: string, token: string, native: boolean, admin = false, buildVolume = false): Pick<FileAccess, "list"> {
  return {
    async list(path, page, signal) {
      const managedRoot = native && !path;
      const writable = !managedRoot && (admin || (!buildVolume && !(path === "/Build" || path.startsWith("/Build/") || path.startsWith("/+"))));
      const entries: FileEntry[] = [];
      const options = { writable, publicFolderCreation: managedRoot && admin };
      await streamSharedFiles(id, managedRoot ? "/" : path, token, signal, files => {
        const batch = files.map(e => ({ ...e, protected: managedRoot ? !(admin && e.path.startsWith("/+")) : e.path === "/Build" || !writable || (!admin && !e.ownedByUser) }));
        for (const e of batch) entries.push(e);
        page?.({ entries: batch, ...options });
      });
      return { entries, ...options };
    },
  };
}

export function sharedAccess(id: string, token: string, admin: boolean, native: boolean, buildVolume = false): FileAccess {
  const access: FileAccess = {
    ...sharedDirectoryAccess(id, token, native, admin, buildVolume),
    readOnly: buildVolume && !admin,
    mkdir: path => createSharedDirectory(id, native && admin && !path.includes("/") ? "/+" + path : path, token),
    async upload(path, file, onProgress, signal) {
      if (native || buildVolume) return uploadSharedFile(id, path, file, token, onProgress, true, signal);
      const stage = childOf(parentOf(path), ".xirang-upload-" + crypto.randomUUID());
      await uploadSharedFile(id, stage, file, token, onProgress, false, signal);
      onProgress?.(file.size);
      try { await access.move(stage, path); }
      catch (error) { await access.remove(stage).catch(() => {}); throw error; }
    },
    async download(path, archive, write, signal) {
      const response = await downloadSharedFile(id, path, token, archive, signal);
      if (!response.body) throw new Error("file_channel_unavailable");
      await response.body.pipeTo(new WritableStream({ write }), { signal });
    },
    move: (path, to) => renameSharedFile(id, path, native && admin && path.startsWith("/+") && !to.includes("/") ? "/+" + to : to, token),
    remove: path => deleteSharedFile(id, path, token),
    async copy(path, to, directory = false) {
      const parent = parentOf(to);
      if (path === to || parent === path || parent.startsWith(path + "/")) throw new Error("invalid_destination");
      if (native || buildVolume || !directory) return copySharedFile(id, path, to, token, directory);
      // Build inside the destination namespace, then publish with its no-replace rename.
      // Each read and write still passes the storage service's normal ownership checks.
      if (path === "/Build") throw new Error("invalid_destination");
      const source = { path, name: path.split("/").at(-1)!, directory: true };
      const stage = childOf(parent, ".xirang-copy-" + crypto.randomUUID());
      await access.mkdir(stage);
      async function copyEntry(entry: Pick<FileEntry, "path" | "name" | "directory">, dest: string) {
        if (!entry.directory) {
          return copySharedFile(id, entry.path, dest, token);
        }
        await access.mkdir(dest);
        for (const child of (await access.list(entry.path)).entries) await copyEntry(child, childOf(dest, child.name));
      }
      try {
        const staged = childOf(stage, "item");
        await copyEntry(source, staged);
        await access.move(staged, to);
      } finally { await access.remove(stage); }
    },
  };
  return access;
}
