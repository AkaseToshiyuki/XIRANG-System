import { memo, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type DragEvent, type KeyboardEvent } from "react";
import { createPortal } from "react-dom";
import { usePreferences } from "../app/preferences";
import { childOf, parentOf, validName, type Directory, type FileAccess, type FileEntry } from "../lib/file-browser";
import { compareNames } from "../lib/storage-order";
import { saveDownload } from "../lib/save-download";
import { formatBytes } from "../lib/format";
import { droppedEntries, uploadBatch, type UploadEntry, type UploadState } from "../lib/upload-batch";
import { LocalFileInput } from "./LocalFileInput";
import { UploadProgress } from "./UploadProgress";
import "./FileBrowser.css";

type Clip = { entry: FileEntry; cut: boolean };
type Menu = { x: number; y: number; entry?: FileEntry; upload?: boolean; trigger?: HTMLElement };
type Listing = Directory & { error?: string; loading?: boolean };
type FolderChoice = { files?: boolean; select: (path: string) => void; cancel: () => void; focusRoot: () => void; canSelect: (path: string) => boolean };
type Props = { title: string; compact?: boolean; initialPath?: string; onClose?: () => void; onTransferActive?: (active: boolean) => void; menuContainer?: () => HTMLElement } & (
  { access: FileAccess; chooseFolder?: never } | { access: Pick<FileAccess, "list">; chooseFolder: FolderChoice }
);
const emptyEntries: FileEntry[] = [];
const folderCache = new WeakMap<FileEntry[], FileEntry[]>();
function sortedFolders(entries: FileEntry[]) {
  const cached = folderCache.get(entries);
  if (cached) return cached;
  const folders = entries.filter(entry => entry.directory).sort((a, b) => compareNames(a.name, b.name));
  folderCache.set(entries, folders);
  return folders;
}
const dragType = "application/x-xirang-file";

export const FileBrowser = memo(function FileBrowser(props: Props) {
  const { access, title, compact, initialPath = "", onClose, onTransferActive, chooseFolder, menuContainer } = props;
  const manager = props.chooseFolder ? undefined : props.access;
  const selecting = Boolean(chooseFolder);
  const foldersOnly = selecting && !chooseFolder?.files;
  const { t } = usePreferences();
  const instance = useId();
  const upload = useRef<HTMLInputElement>(null);
  const folder = useRef<HTMLInputElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const fileList = useRef<HTMLDivElement>(null);
  const pointerType = useRef("");
  const filter = useRef<HTMLInputElement>(null);
  const breadcrumbs = useRef<HTMLElement>(null);
  const parentButton = useRef<HTMLButtonElement>(null);
  const lastPath = useRef(initialPath);
  const [history, setHistory] = useState({ paths: [initialPath], index: 0 });
  const path = history.paths[history.index];
  const [cache, setCache] = useState(new Map<string, Listing>());
  const requests = useRef(new Map<string, AbortController>());
  const [error, reportError] = useState("");
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [search, setSearch] = useState("");
  const [sort, setSort] = useState("name");
  const [selection, setSelection] = useState<string>();
  const select = (entry?: FileEntry) => setSelection(entry?.path);
  const [clip, setClip] = useState<Clip>();
  const [menu, setMenu] = useState<Menu>();
  const [dropPath, setDropPath] = useState<string>();
  const [busy, setBusy] = useState(false);
  const locked = useRef(false);
  const [transferring, setTransferring] = useState(false);
  const transferLock = useRef(false);
  const [pageIndex, setPageIndex] = useState(0);
  const [expandedLimits, setExpandedLimits] = useState<Record<string, number>>({});
  const activeDownload = useRef<AbortController>();
  const activeUpload = useRef<AbortController>();
  const transferPaths = useRef<string[]>([]);
  const [received, setReceived] = useState<number>();
  const [progress, setProgress] = useState<UploadState>();
  const mounted = useRef(false);
  const listing = cache.get(path);
  const { entries = emptyEntries, writable = false } = listing || {};
  const msg = (cause: unknown) => {
    const reason = cause instanceof Error ? cause.message : "";
    const errors: Record<string, string> = {
      "file exists": t("已有同名文件或文件夹，请使用其他名称", "A file or folder with this name already exists. Choose another name."),
      "permission denied": t("没有此操作所需的权限", "You do not have permission for this operation."),
      "read-only file system": t("此文件系统为只读", "This filesystem is read only."),
      "no such file or directory": t("找不到文件或文件夹，请刷新目录", "File or folder not found. Refresh the folder."),
      invalid_destination: t("请选择其他目标目录", "Choose a different destination"),
      invalid_name: t("请输入有效的文件名", "Enter a valid file name"),
      file_channel_unavailable: t("文件连接已断开，请刷新或重新连接终端", "File connection lost. Refresh or reconnect the terminal."),
      file_list_failed: t("无法读取文件夹", "Could not read folder"),
      "shared storage source export unavailable": t("源节点尚未成功导出此共享目录。导出恢复后可重试。", "The source node has not exported this folder. Retry once the export is available."),
      "shared storage source file access unavailable": t("无法连接源节点的文件服务。请管理员检查 SSH 连接和文件操作授权。", "Cannot reach the source file service. Ask an administrator to check SSH connectivity and file access."),
      file_operation_timeout: t("操作超时，请刷新查看结果", "Operation timed out. Refresh to check the result."),
      cross_device_move: t("跨文件系统移动请先复制，完成后再删除源文件", "Copy across filesystems first, then remove the source"),
    };
    return Object.hasOwn(errors, reason.toLowerCase()) ? errors[reason.toLowerCase()] : reason || t("文件操作失败", "File operation failed");
  };
  const load = useCallback(async (dir: string) => {
    requests.current.get(dir)?.abort();
    const request = new AbortController();
    requests.current.set(dir, request);
    const current = () => mounted.current && requests.current.get(dir) === request;
    const entries: FileEntry[] = [];
    let nextPaint = 0;
    function publish(list: Listing) {
      if (current()) setCache(old => new Map(old).set(dir, list));
    }
    if (selecting) publish({ entries: [], writable: false, loading: true });
    try {
      const result = await access.list(dir, batch => {
        for (const e of batch.entries) entries.push(e);
        if (current() && performance.now() >= nextPaint) {
          nextPaint = performance.now() + 150;
          publish({ ...batch, entries: entries.slice(), loading: true });
        }
      }, request.signal);
      publish(result);
    } catch (cause) {
      publish({ entries: [], writable: false, error: cause instanceof Error && cause.message ? cause.message : "file_list_failed" });
    } finally { if (current()) requests.current.delete(dir); }
  }, [access, selecting]);
  useEffect(() => {
    mounted.current = true;
    void load(initialPath);
    if (initialPath && !selecting && !compact) void load("");
    return () => { mounted.current = false; activeDownload.current?.abort(); activeUpload.current?.abort(); for (const request of requests.current.values()) request.abort(); requests.current.clear(); };
  }, [compact, initialPath, load, selecting]);
  useEffect(() => { if (compact && !selecting) fileList.current?.focus({ preventScroll: true }); }, [compact, selecting]);
  useEffect(() => { const nav = breadcrumbs.current; if (nav) nav.scrollLeft = nav.scrollWidth; }, [path]);
  useEffect(() => {
    if (lastPath.current === path) return;
    lastPath.current = path;
    if (chooseFolder) {
      if (path) parentButton.current?.focus();
      else chooseFolder.focusRoot();
    }
  }, [chooseFolder, path]);
  useLayoutEffect(() => {
    const element = menuRef.current;
    if (!menu || !element) return;
    const rect = element.getBoundingClientRect();
    element.style.left = Math.max(4, Math.min(menu.x, window.innerWidth - rect.width - 4)) + "px";
    element.style.top = Math.max(4, Math.min(menu.y, window.innerHeight - rect.height - 4)) + "px";
    (element.querySelector<HTMLButtonElement>("button:not(:disabled)") || element).focus({ preventScroll: true });
    const hide = (e: Event) => {
      if (e.type === "resize" || (e.target instanceof Node && !element.contains(e.target) && !menu.trigger?.contains(e.target))) setMenu(undefined);
    };
    window.addEventListener("pointerdown", hide);
    window.addEventListener("resize", hide);
    document.addEventListener("wheel", hide, true);
    return () => {
      window.removeEventListener("pointerdown", hide);
      window.removeEventListener("resize", hide);
      document.removeEventListener("wheel", hide, true);
    };
  }, [menu]);
  function navigate(dir: string, index?: number) {
    if (selecting && dir !== path) {
      requests.current.get(path)?.abort();
      requests.current.delete(path);
    }
    if (dir !== path && requests.current.has(path)) {
      requests.current.get(path)?.abort();
      requests.current.delete(path);
      setCache(old => { const next = new Map(old); next.delete(path); return next; });
    }
    setHistory(old => {
      if (index !== undefined) return { paths: old.paths, index };
      if (old.paths[old.index] === dir) return old;
      return { paths: [...old.paths.slice(0, old.index + 1), dir], index: old.index + 1 };
    });
    setPageIndex(0); select(); setSearch(""); setMenu(undefined); reportError(""); if (!transferLock.current) setProgress(undefined);
    setExpanded(prev => { const next = new Set(prev); for (let p = dir; p; p = parentOf(p)) next.add(p); return next; });
    void load(dir);
  }
  function visit(index: number) {
    if (index >= 0 && index < history.paths.length) navigate(history.paths[index], index);
  }
  async function run(action: () => Promise<void>, refresh: string[] = [path], background = false) {
    const lock = background ? transferLock : locked;
    if (lock.current) return;
    lock.current = true;
    if (background) { setTransferring(true); setProgress(undefined); } else setBusy(true);
    setMenu(undefined); reportError("");
    try {
      await action();
    } catch (cause) { if (mounted.current) reportError(msg(cause)); }
    finally {
      for (const dir of new Set(refresh)) {
        await load(dir);
      }
      lock.current = false; if (mounted.current) { if (background) setTransferring(false); else setBusy(false); }
    }
  }
  function askName(label: string, initial = "") {
    const name = window.prompt(label, initial);
    if (name && !validName(name)) { reportError(msg(new Error("invalid_name"))); return null; }
    return name;
  }
  const mkdirLabel = listing?.publicFolderCreation ? t("新建公用文件夹", "New public folder") : t("新建文件夹", "New folder");
  const canCreateFolder = Boolean(manager && (writable || listing?.publicFolderCreation));
  function mkdir() {
    if (!manager) return;
    const name = askName(listing?.publicFolderCreation ? mkdirLabel : t("新文件夹名称", "New folder name"));
    if (name) void run(() => manager.mkdir(childOf(path, name)));
  }
  function transferConflict(path: string) {
    const conflict = transferPaths.current.some(active => active === path || active.startsWith(path + "/") || path.startsWith(active + "/"));
    if (conflict) reportError(t("此路径正在传输，请等待传输结束", "A transfer is using this path. Wait for it to finish."));
    return conflict;
  }
  function rename(entry: FileEntry) {
    if (!manager || transferConflict(entry.path)) return;
    const name = askName(t("新的名称", "New name"), entry.name);
    if (name && name !== entry.name && !transferConflict(childOf(parentOf(entry.path), name))) void run(() => manager.move(entry.path, childOf(parentOf(entry.path), name)));
  }
  function remove(entry: FileEntry) {
    if (!manager || transferConflict(entry.path)) return;
    if (window.confirm(t('删除“' + entry.name + '”？', 'Delete “' + entry.name + '”?'))) {
      void run(async () => { await manager.remove(entry.path); select(undefined); });
    }
  }
  function download(entry: FileEntry) {
    if (!manager) return;
    void run(async () => {
      const controller = new AbortController();
      activeDownload.current = controller;
      transferPaths.current = [entry.path];
      onTransferActive?.(true);
      setReceived(0);
      let bytes = 0, lastUpdate = 0;
      try {
        await saveDownload(entry.name + (entry.directory ? ".zip" : ""), write =>
          manager.download(entry.path, entry.directory, async chunk => {
            await write(chunk);
            bytes += chunk.byteLength;
            const now = performance.now();
            if (now - lastUpdate >= 150 && !controller.signal.aborted) {
              setReceived(bytes);
              lastUpdate = now;
            }
          }, controller.signal), controller.signal);
      } catch (cause) {
        if (!(cause instanceof DOMException && cause.name === "AbortError")) throw cause;
      } finally {
        if (activeDownload.current === controller) {
          activeDownload.current = undefined;
          transferPaths.current = [];
          if (mounted.current) { setReceived(undefined); onTransferActive?.(false); }
        }
      }
    }, [], true);
  }
  function transfer(item: Clip, dir: string) {
    if (!manager) return;
    const { entry, cut } = item;
    if (dir === entry.path || dir.startsWith(entry.path + "/")) { reportError(msg(new Error("invalid_destination"))); return; }
    let name = entry.name;
    if (dir === parentOf(entry.path)) {
      if (cut) return;
      const chosen = askName(t("副本名称", "Copy name"), entry.name + t(" - 副本", " - copy"));
      if (!chosen || chosen === name) return;
      name = chosen;
    }
    void run(async () => {
      const target = childOf(dir, name);
      if (transferConflict(target) || (cut && transferConflict(entry.path))) return;
      if (cut) {
        try { await manager.move(entry.path, target); }
        catch (err) {
          if (!(err instanceof Error) || err.message !== "cross_device_move") throw err;
          await manager.copy(entry.path, target, entry.directory);
          if (window.confirm(t("跨卷复制已完成。删除源文件或目录“" + entry.name + "”？", "Copy across volumes completed. Remove the source “" + entry.name + "”?"))) await manager.remove(entry.path);
        }
      } else await manager.copy(entry.path, target, entry.directory);
      if (cut && clip?.entry.path === entry.path) setClip(undefined);
      select(undefined);
    }, [dir, parentOf(entry.path)]);
  }
  function startUpload(dir: string, collect: () => UploadEntry[] | Promise<UploadEntry[]>) {
    if (!manager || manager.readOnly) return;
    void run(async () => {
      const controller = new AbortController();
      activeUpload.current = controller;
      let state: UploadState = { phase: "preparing", loaded: 0, total: 0 };
      let frame = 0;
      setProgress(state);
      onTransferActive?.(true);
      try {
        const entries = await collect();
        transferPaths.current = entries.map(entry => childOf(dir, entry.path));
        await uploadBatch(manager, dir, entries, next => {
          state = next;
          if (mounted.current && !frame) frame = requestAnimationFrame(() => {
            frame = 0;
            if (mounted.current) setProgress(state);
          });
        }, controller.signal);
      } catch (cause) {
        if (controller.signal.aborted) { state = { ...state, phase: "canceled" }; return; }
        state = { ...state, phase: "failed" };
        throw cause;
      } finally {
        activeUpload.current = undefined;
        transferPaths.current = [];
        cancelAnimationFrame(frame);
        if (mounted.current) { setProgress(state); onTransferActive?.(false); }
      }
    }, [dir], true);
  }
  function uploadFiles(files: File[], dir: string) {
    if (files.length) startUpload(dir, () => files.map(file => ({ path: file.webkitRelativePath || file.name, file })));
  }
  function dropHandlers(dir: string) {
    if (!manager) return {};
    return {
      onDragOver(e: DragEvent) {
        if (!e.dataTransfer.types.some(type => type === dragType || type === "Files")) return;
        e.preventDefault(); e.stopPropagation();
        if (busy || manager.readOnly || cache.get(dir)?.writable === false) { e.dataTransfer.dropEffect = "none"; setDropPath(undefined); return; }
        setDropPath(dir);
        e.dataTransfer.dropEffect = e.ctrlKey || e.altKey || e.dataTransfer.effectAllowed === "copy" || e.dataTransfer.types.includes("Files") ? "copy" : "move";
      },
      onDrop(e: DragEvent) {
        e.preventDefault(); e.stopPropagation(); setDropPath(undefined);
        if (busy || manager.readOnly || cache.get(dir)?.writable === false) return;
        if (e.dataTransfer.types.includes("Files") || e.dataTransfer.files.length) {
          const items: (FileSystemEntry | File)[] = [];
          for (const item of Array.from(e.dataTransfer.items)) {
            if (item.kind !== "file") continue;
            const entry = item.webkitGetAsEntry?.() ?? item.getAsFile();
            if (entry) items.push(entry);
          }
          if (items.length) startUpload(dir, () => droppedEntries(items));
          else uploadFiles(Array.from(e.dataTransfer.files), dir);
          return;
        }
        const payload = e.dataTransfer.getData(dragType);
        if (!payload) return;
        try {
          const data = JSON.parse(payload);
          const entry = entries.find(item => item.path === data.path);
          if (data.instance === instance && entry) transfer({ entry, cut: !entry.protected && !(e.ctrlKey || e.altKey) }, dir);
        } catch { return; }
      },
    };
  }
  function useClip(entry: FileEntry, cut: boolean) {
    setClip({ entry, cut }); setMenu(undefined); fileList.current?.focus();
  }
  function open(entry: FileEntry) {
    if (entry.directory) navigate(entry.path);
    else download(entry);
  }
  function fromButton(button: HTMLElement, entry?: FileEntry, upload = false) {
    const rect = button.getBoundingClientRect();
    setMenu({ x: rect.left, y: rect.bottom + 3, entry, trigger: button, upload });
  }
  function menuKeys(e: KeyboardEvent<HTMLDivElement>) {
    e.stopPropagation();
    if (e.key === "Escape" || e.key === "Tab") {
      setMenu(undefined); (menu?.trigger || fileList.current)?.focus({ preventScroll: true });
      if (e.key === "Escape") e.preventDefault();
      return;
    }
    const buttons = Array.from(e.currentTarget.querySelectorAll<HTMLButtonElement>("button:enabled"));
    const index = buttons.indexOf(document.activeElement as HTMLButtonElement);
    if (!buttons.length) return;
    const last = buttons.length - 1;
    const next = { ArrowDown: (index + 1) % buttons.length, ArrowUp: (index + last) % buttons.length, Home: 0, End: last }[e.key];
    if (next !== undefined) { e.preventDefault(); buttons[next]?.focus(); }
  }
  function keyboard(e: KeyboardEvent) {
    const key = e.key.toLowerCase();
    const target = e.target as HTMLElement;
    if (!manager || menu || busy) return;
    if ((e.ctrlKey || e.metaKey) && key === "f") {
      filter.current?.focus(); filter.current?.select();
    } else if (target === filter.current && key === "escape") {
      setSearch(""); fileList.current?.focus();
    } else if (target.closest("input,select")) return;
    else if (e.altKey && key === "arrowleft") visit(history.index - 1);
    else if (e.altKey && key === "arrowright") visit(history.index + 1);
    else if (e.altKey && key === "arrowup" && path) navigate(parentOf(path));
    else if (key === "escape" && onClose) onClose();
    else if (target !== fileList.current) return;
    else if (e.ctrlKey || e.metaKey) {
      if (key === "v" && clip && writable) transfer(clip, path);
      else if (selected && (key === "c" || (key === "x" && !selected.protected))) useClip(selected, key === "x");
      else return;
    } else if (["arrowdown", "arrowup", "home", "end"].includes(key) && visible.length) {
      const current = selected ? visible.indexOf(selected) : -1;
      const next = key === "home" ? 0 : key === "end" ? visible.length - 1 : Math.min(visible.length - 1, Math.max(0, current + (key === "arrowdown" ? 1 : -1)));
      setPageIndex(Math.floor(next / pageSize)); select(visible[next]);
      requestAnimationFrame(() => document.getElementById(rowID(next))?.scrollIntoView({ block: "nearest" }));
    } else if (key === "enter" && selected) open(selected);
    else if (key === "delete" && selected && !selected.protected) remove(selected);
    else if (key === "f2" && selected && !selected.protected) rename(selected);
    else if (key === "contextmenu" || (e.shiftKey && key === "f10")) {
      const row = selected ? document.getElementById(rowID(visible.indexOf(selected))) : fileList.current;
      const rect = row?.getBoundingClientRect();
      if (rect) setMenu({ x: rect.left + 8, y: rect.bottom, entry: selected });
    } else return;
    e.preventDefault(); e.stopPropagation();
  }
  const parts = path.split("/").filter(Boolean);
  const sorted = useMemo(() => (foldersOnly ? entries.filter(entry => entry.directory) : [...entries]).sort((a, b) =>
    Number(b.directory) - Number(a.directory) ||
    (sort === "size" ? b.sizeBytes - a.sizeBytes : sort === "date" ? Date.parse(b.modifiedAt) - Date.parse(a.modifiedAt) : 0) ||
    compareNames(a.name, b.name)), [entries, foldersOnly, sort]);
  const query = search.trim().toLocaleLowerCase();
  const visible = useMemo(() => query ? sorted.filter(file => file.name.toLocaleLowerCase().includes(query)) : sorted, [sorted, query]);
  const pageSize = 160;
  const lastPage = Math.max(0, Math.ceil(visible.length / pageSize) - 1);
  const page = Math.min(pageIndex, lastPage);
  const start = page * pageSize;
  const selected = visible.find(e => e.path === selection);
  const rowID = (index: number) => instance + "-row-" + index;
  const rootName = compact ? "~" : t("根目录", "Root");
  function tree(parent: string): React.ReactNode {
    const dirs = sortedFolders(cache.get(parent)?.entries ?? emptyEntries);
    const limit = expandedLimits[parent] || 80;
    return <>{dirs.slice(0, limit).map(entry => <div className="file-branch" key={entry.path}>
      <button type="button" {...dropHandlers(entry.path)} data-drop={dropPath === entry.path || undefined}
        onContextMenu={e => { e.preventDefault(); setMenu({ x: e.clientX, y: e.clientY, entry, trigger: e.currentTarget }); }}
        aria-current={path === entry.path ? "location" : undefined} aria-expanded={expanded.has(entry.path)} onClick={() => {
          if (path === entry.path && expanded.has(path)) setExpanded(old => { const next = new Set(old); next.delete(path); return next; });
          else navigate(entry.path);
        }}><Icon name={expanded.has(entry.path) ? "down" : "right"} /><Icon name="folder" /><span>{entry.name}</span></button>
      {expanded.has(entry.path) && tree(entry.path)}
    </div>)}{dirs.length > limit && <button type="button" onClick={() => setExpandedLimits(old => ({ ...old, [parent]: limit + 80 }))}>{t("显示更多文件夹", "Show more folders")}</button>}</>;
  }
  const item = menu?.entry;
  const pasteTarget = item?.directory ? item.path : path;
  const filterLabel = t("筛选当前文件夹", "Filter current folder");
  const refreshLabel = t("刷新当前文件夹", "Refresh current folder");
  return <section className={"file-browser explorer" + (compact ? " explorer-compact" : "") + (selecting ? " file-browser-picker" : "")} aria-label={title} onKeyDown={keyboard}
    onDragEnd={() => setDropPath(undefined)} onDragLeave={e => {
      if (!(e.relatedTarget instanceof Node) || !e.currentTarget.contains(e.relatedTarget)) setDropPath(undefined);
    }}>
    {!selecting && <div className="file-heading"><strong className="file-location">{title}</strong>
      {onClose && <button type="button" className="file-icon-button" aria-label={t("关闭文件管理器", "Close file manager")} onClick={onClose}><Icon name="close" /></button>}
    </div>}
    <div className="file-address">
      <div className="file-nav-controls">
        <NavButton icon="back" label={t("后退", "Back")} disabled={!history.index} click={() => visit(history.index - 1)} />
        <NavButton icon="forward" label={t("前进", "Forward")} disabled={history.index + 1 >= history.paths.length} click={() => visit(history.index + 1)} />
        <NavButton buttonRef={parentButton} icon="up" label={selecting ? t("上一级", "Parent") : t("上一级", "Up one folder")} disabled={!path} click={() => navigate(parentOf(path))} />
      </div>
      <nav ref={breadcrumbs} aria-label={t("当前文件夹路径", "Current folder path")}>
        {selecting ? <code>{path.startsWith("/") ? path : "/" + path}</code> : <><button type="button" {...dropHandlers("")} data-drop={dropPath === "" || undefined} aria-current={!path ? "location" : undefined} onClick={() => navigate("")}>{rootName}</button>
        {parts.map((segment, i) => {
          const dir = (path.startsWith("/") ? "/" : "") + parts.slice(0, i + 1).join("/");
          return <span key={dir}><Icon name="right" /><button type="button" {...dropHandlers(dir)} data-drop={dropPath === dir || undefined}
            aria-current={dir === path ? "location" : undefined} onClick={() => navigate(dir)}>{cache.get(parentOf(dir))?.entries.find(e => e.path === dir)?.name || segment}</button></span>;
        })}</>}
      </nav>
      <NavButton icon="refresh" label={refreshLabel} disabled={busy} click={() => void run(() => load(path), [])} />
    </div>
    <div className="file-command-bar">
      {manager && <div className="file-commands">
        <button type="button" disabled={busy || !canCreateFolder} onClick={mkdir}><Icon name="newFolder" />{mkdirLabel}</button>
        <button type="button" disabled={transferring || !writable} aria-haspopup="menu" aria-expanded={!!menu?.upload}
          onClick={e => menu?.upload ? setMenu(undefined) : fromButton(e.currentTarget, undefined, true)}>
          <Icon name="upload" />{t("上传", "Upload")}<Icon name="down" />
        </button>
        {clip && <button type="button" disabled={busy || !writable} title={clip.entry.name} onClick={() => transfer(clip, path)}><Icon name="paste" />{t("粘贴", "Paste")}</button>}
      </div>}
      <div className="file-view-controls">
        <label className="file-filter"><Icon name="search" /><input type="search" ref={filter} value={search} onChange={e => { setPageIndex(0); setSearch(e.target.value); }} aria-label={filterLabel} placeholder={filterLabel} /></label>
        <label className="file-sort"><Icon name="sort" /><select aria-label={t("排序", "Sort by")} value={sort} onChange={e => { setPageIndex(0); setSort(e.target.value); }}>
          <option value="name">{t("名称", "Name")}</option><option value="date">{t("最近修改", "Last modified")}</option><option value="size">{t("大小", "Size")}</option>
        </select></label>
      </div>
      {manager && <><LocalFileInput ref={upload} multiple label={t("上传文件", "Upload files")} onFiles={files => uploadFiles(files, path)} />
        <LocalFileInput ref={folder} multiple directory label={t("上传文件夹", "Upload folder")} onFiles={files => uploadFiles(files, path)} /></>}
    </div>
    {progress && <UploadProgress state={progress} />}
    {error && <div className="file-error" role="alert">{error}</div>}
    <div className="file-browser-workspace">
      {!compact && !selecting && <aside className="file-directory-tree" aria-label={t("目录树", "Folder tree")}>
        <button type="button" {...dropHandlers("")} data-drop={dropPath === "" || undefined} aria-current={!path ? "location" : undefined} onClick={() => navigate("")}><Icon name="folder" />{rootName}</button>{tree("")}
      </aside>}
      <div className="file-list-pane" role="grid" aria-label={t("文件列表", "File list")} tabIndex={selecting ? undefined : 0} aria-busy={selecting ? !listing || listing.loading : undefined}
        aria-activedescendant={selected ? rowID(visible.indexOf(selected)) : undefined} ref={fileList}
        {...dropHandlers(path)} data-drop={dropPath === path || undefined} onClick={e => {
          if (!(e.target as HTMLElement).closest(".file-row")) select();
        }} onContextMenu={manager ? e => { e.preventDefault(); select(); setMenu({ x: e.clientX, y: e.clientY }); } : undefined}>
        <div className="file-table-head" role="row">
          <span role="columnheader">{t("名称", "Name")}</span><span role="columnheader">{t("所有者", "Owner")}</span>
          <span role="columnheader">{t("修改时间", "Modified")}</span><span role="columnheader">{t("大小", "Size")}</span>
          {manager && <span role="columnheader"><span className="sr-only">{t("操作", "Actions")}</span></span>}
        </div>
        <div className="file-tree" role="rowgroup">{visible.slice(start, start + pageSize).map((entry, index) => <div className="file-row" role="row" key={entry.path} id={rowID(start + index)}
          {...(manager ? {
            "aria-selected": selected?.path === entry.path, "data-drop": dropPath === entry.path || undefined, "data-cut": clip?.cut && clip.entry.path === entry.path || undefined,
            draggable: !busy, onDragStart: (e: DragEvent) => {
              select(entry); e.dataTransfer.setData(dragType, JSON.stringify({ instance, path: entry.path })); e.dataTransfer.effectAllowed = entry.protected ? "copy" : "copyMove";
            }, ...(entry.directory ? dropHandlers(entry.path) : {}),
            onPointerDown: (e: React.PointerEvent) => { pointerType.current = e.pointerType; },
            onClick: () => { select(entry); fileList.current?.focus({ preventScroll: true }); if (pointerType.current === "touch" && !busy) open(entry); },
            onDoubleClick: () => { if (!busy && pointerType.current !== "touch") open(entry); },
            onContextMenu: (e: React.MouseEvent) => { e.preventDefault(); e.stopPropagation(); select(entry); setMenu({ x: e.clientX, y: e.clientY, entry }); },
          } : {})}>
          <span role="gridcell" className="file-name" title={entry.name}>{selecting
            ? <button className="file-folder-choice" type="button" disabled={!entry.directory && !chooseFolder?.canSelect(entry.path)} onClick={() => entry.directory ? navigate(entry.path) : chooseFolder?.select(entry.path)}><FileName entry={entry} /></button>
            : <FileName entry={entry} />}</span>
          <span role="gridcell">{entry.owner || "—"}</span><span role="gridcell">{entry.modifiedAt && !entry.modifiedAt.startsWith("0001-") ? new Date(entry.modifiedAt).toLocaleString() : "—"}</span>
          <span role="gridcell">{entry.directory ? "—" : formatBytes(entry.sizeBytes)}</span>
          {manager && <div role="gridcell" className="file-actions"><button type="button" tabIndex={selected?.path === entry.path ? 0 : -1} aria-label={t("操作 ", "Actions for ") + entry.name} aria-haspopup="menu"
            onDoubleClick={e => e.stopPropagation()} onClick={e => { e.stopPropagation(); select(entry); fromButton(e.currentTarget, entry); }}><Icon name="more" /></button></div>}
        </div>)}</div>
        {!visible.length && <div className="file-empty">
          {listing?.error ? <><span role="alert">{msg(new Error(listing.error))}</span><button type="button" onClick={() => void run(() => load(path), [])} disabled={busy}>{t("重试", "Retry")}</button></>
            : <span role="status">{!listing || listing.loading ? t("正在读取目录…", "Loading folder…") : search ? t("没有匹配的文件", "No matching files") : foldersOnly ? t("此目录没有子文件夹", "This folder has no subfolders") : t("空文件夹", "Empty folder")}</span>}
        </div>}
      </div>
    </div>
    {(!selecting || lastPage > 0) && <div className="file-status">{manager && <span role="status">{received !== undefined ? t("正在下载", "Downloading") + " · " + formatBytes(received) : listing && !listing.error ? t(visible.length + " 项", visible.length + (visible.length === 1 ? " item" : " items")) : ""}</span>}
      {transferring && (activeUpload.current || activeDownload.current) && <button type="button" onClick={() => (activeUpload.current || activeDownload.current)?.abort()}>{t("取消传输", "Cancel transfer")}</button>}
      {listing?.loading && <span>{t("正在读取目录…", "Loading folder…")}</span>}
      {lastPage > 0 && <nav className="file-pages" aria-label={t("文件列表分页", "File list pages")}>
        <NavButton icon="back" label={t("上一页", "Previous page")} disabled={page === 0} click={() => { select(); setPageIndex(page - 1); }} />
        <span>{page + 1} / {lastPage + 1}</span>
        <NavButton icon="forward" label={t("下一页", "Next page")} disabled={page === lastPage} click={() => { select(); setPageIndex(page + 1); }} />
      </nav>}
      {manager && listing && !listing.error && !canCreateFolder && <span>{t("只读", "Read only")}</span>}
    </div>}
    {chooseFolder && <footer className="file-picker-actions"><button type="button" className="secondary-button" onClick={chooseFolder.cancel}>{t("取消", "Cancel")}</button>{foldersOnly && <button type="button" className="primary-button" disabled={!chooseFolder.canSelect(path) || !listing || listing.loading || !!listing.error} onClick={() => chooseFolder.select(path)}>{t("选择当前文件夹", "Select current folder")}<span aria-hidden="true">→</span></button>}</footer>}
    {manager && menu && createPortal(<div ref={menuRef} role="menu" tabIndex={-1} className="explorer-menu" onKeyDown={menuKeys}
      style={{ left: menu.x, top: menu.y }} onClick={() => { setMenu(undefined); (menu.trigger || fileList.current)?.focus({ preventScroll: true }); }}>
      {menu.upload ? <>
        <button role="menuitem" disabled={transferring || !writable} onClick={() => upload.current?.click()}>{t("上传文件", "Upload files")}</button>
        <button role="menuitem" disabled={transferring || !writable} onClick={() => folder.current?.click()}>{t("上传文件夹", "Upload folder")}</button>
      </> : <>
        {item && <>
          <button role="menuitem" disabled={busy || (!item.directory && transferring)} onClick={() => open(item)}>{item.directory ? t("打开", "Open") : t("下载", "Download")}<kbd aria-hidden="true">Enter</kbd></button>
          {item.directory && <button role="menuitem" disabled={transferring} onClick={() => download(item)}>{t("下载文件夹", "Download folder")}</button>}
          <div role="separator" />
          <button role="menuitem" disabled={busy} onClick={() => useClip(item, false)}>{t("复制", "Copy")}</button>
          <button role="menuitem" disabled={busy || item.protected} onClick={() => useClip(item, true)}>{t("剪切", "Cut")}</button>
        </>}
        <button role="menuitem" disabled={busy || manager.readOnly || !clip || (item?.directory ? cache.get(pasteTarget)?.writable === false : !writable)} onClick={() => { if (clip) transfer(clip, pasteTarget); }}>{t("粘贴", "Paste")}</button>
        {item ? <>
          <div role="separator" />
          <button role="menuitem" disabled={busy || item.protected} onClick={() => rename(item)}>{t("重命名", "Rename")}<kbd aria-hidden="true">F2</kbd></button>
          <button role="menuitem" className="explorer-delete" disabled={busy || item.protected} onClick={() => remove(item)}>{t("删除", "Delete")}</button>
        </> : <button role="menuitem" disabled={busy || !canCreateFolder} onClick={mkdir}>{mkdirLabel}</button>}
      </>}
    </div>, menuContainer?.() ?? document.body)}
  </section>;
});

const iconPaths = {
  back: "m14 5-7 7 7 7", forward: "m10 5 7 7-7 7", up: "m5 12 7-7 7 7 M12 5v15", down: "m6 9 6 6 6-6", right: "m9 6 6 6-6 6",
  refresh: "M20 4v6h-6 M20 10a8.2 8.2 0 1 0 .2 4", close: "m5 5 14 14 M19 5 5 19",
  folder: "M3 6h6l2 3h10v10H3z", newFolder: "M3 6h6l2 3h10v10H3z M12 11v6 M9 14h6",
  file: "M6 3h8l4 4v14H6z M14 3v5h4", upload: "M12 16V3 m-6 6 6-6 6 6 M4 16v4h16v-4",
  paste: "M8 5H5v16h14V5h-3 M9 3h6v4H9z", search: "M16 10a6 6 0 1 1-12 0 6 6 0 1 1 12 0z m-2 5 6 6",
  sort: "M3 6h16 M3 12h11 M3 18h6", more: "M5 12h.1 M12 12h.1 M19 12h.1"
};
function Icon({ name }: { name: keyof typeof iconPaths }) {
  return <svg className={"file-icon file-icon-" + name} aria-hidden="true" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={name === "more" ? 3 : 1.7}
    strokeLinecap="round" strokeLinejoin="round"><path d={iconPaths[name]} /></svg>;
}
function FileName({ entry }: { entry: FileEntry }) {
  return <><Icon name={entry.directory ? "folder" : "file"} /><strong>{entry.name}</strong></>;
}
function NavButton({ icon, label, disabled, click, buttonRef }: { icon: keyof typeof iconPaths; label: string; disabled: boolean; click: () => void; buttonRef?: React.Ref<HTMLButtonElement> }) {
  return <button ref={buttonRef} className="file-icon-button" type="button" disabled={disabled} title={label} aria-label={label} onClick={click}><Icon name={icon} /></button>;
}
