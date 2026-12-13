import { useEffect, useId, useMemo, useRef, useState } from "react";
import { getSharedSpaces } from "../api/client";
import type { SharedSpace } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { sharedAccess, sharedDirectoryAccess } from "../lib/file-browser";
import { compareSharedSpaces } from "../lib/storage-order";
import { FileBrowser } from "./FileBrowser";

type Props = {
  token: string;
  initialSpaceID: string;
  initialPath: string;
  chooseFile?: "build" | "manifest";
  onClose: () => void;
};

export function SharedPathPicker(props: Props & { onSelect: (spaceID: string, path: string) => void; output?: boolean; isAdmin?: boolean }) {
  return <SharedFilesDialog {...props} />;
}

export function SharedFileManagerDialog(props: Props & { isAdmin: boolean }) {
  return <SharedFilesDialog {...props} />;
}

function SharedFilesDialog({ token, initialSpaceID, initialPath, chooseFile, onSelect, output = false, isAdmin = false, onClose }: Props & {
  onSelect?: (spaceID: string, path: string) => void;
  output?: boolean;
  isAdmin?: boolean;
}) {
  const { t } = usePreferences();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const titleID = useId();
  const spaceRef = useRef<HTMLSelectElement>(null);
  const [spaces, setSpaces] = useState<SharedSpace[]>([]);
  const [spaceID, setSpaceID] = useState(initialSpaceID);
  const [startPath, setStartPath] = useState(initialPath);
  const [error, setError] = useState("");
  const [transferActive, setTransferActive] = useState(false);
  const selectedSpace = spaces.find(space => space.id === spaceID);
  const native = Boolean(selectedSpace?.ownerGeneration);
  const buildVolume = selectedSpace?.purpose === "build";
  const browserStartPath = buildVolume && startPath === "/" ? "" : startPath;
  const chooseAccess = useMemo(() => sharedDirectoryAccess(spaceID, token, native), [spaceID, token, native]);
  const manageAccess = useMemo(() => sharedAccess(spaceID, token, isAdmin, native, buildVolume), [spaceID, token, isAdmin, native, buildVolume]);

  useEffect(() => {
    const dialog = dialogRef.current!;
    const trigger = document.activeElement;
    dialog.showModal();
    return () => {
      dialog.close();
      if (trigger instanceof HTMLElement && trigger.isConnected) trigger.focus();
    };
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    getSharedSpaces(token, controller.signal).then(items => {
      if (controller.signal.aborted) return;
      const active = items.filter(item => (item.status === "active" || item.status === "degraded") && (chooseFile !== "build" || item.purpose === "build") && (!output || isAdmin || item.purpose !== "build")).sort(compareSharedSpaces);
      setSpaces(active);
      setSpaceID(current => active.some(space => space.id === current) ? current : active[0]?.id || "");
      if (initialSpaceID && !active.some(space => space.id === initialSpaceID)) setStartPath("");
      setError(chooseFile === "build" && !active.length ? t("没有可用的 Build 卷", "No Build volume is available") : "");
    }).catch(cause => {
      if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : t("无法读取共享空间", "Unable to load shared spaces"));
    });
    return () => controller.abort();
  }, [initialSpaceID, isAdmin, output, chooseFile, t, token]);

  const title = chooseFile ? t("选择文件", "Select file") : onSelect ? t("选择文件夹", "Select folder") : t("文件管理器", "File manager");
  const close = () => { if (!transferActive) onClose(); };
  function canSelect(path: string) {
    if (error || (chooseFile && /[\r\n]/.test(path))) return false;
    if (!path) return buildVolume || (output && !native);
    return !output || isAdmin || !native || !(path === "/Build" || path.startsWith("/Build/") || path.startsWith("/+"));
  }
  return <dialog ref={dialogRef} className="path-picker" aria-labelledby={titleID} aria-modal="true"
    onCancel={event => { event.preventDefault(); close(); }}
    onMouseDown={event => {
      if (event.target !== event.currentTarget) return;
      const box = event.currentTarget.getBoundingClientRect();
      if (event.clientX < box.left || event.clientX > box.right || event.clientY < box.top || event.clientY > box.bottom) {
        event.preventDefault();
        close();
      }
    }}
    onKeyDown={event => {
      if (event.key !== "Tab" || event.defaultPrevented) return;
      const controls = Array.from(event.currentTarget.querySelectorAll<HTMLElement>("button, select, input, [tabindex='0']"))
        .filter(control => !control.matches(":disabled") && control.tabIndex >= 0 && control.getClientRects().length > 0);
      const first = controls[0], last = controls[controls.length - 1];
      if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last?.focus(); }
      else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first?.focus(); }
    }}>
    <header><h2 id={titleID}>{title}</h2><button type="button" disabled={transferActive} aria-label={chooseFile ? t("关闭文件选择器", "Close file picker") : onSelect ? t("关闭文件夹选择器", "Close folder picker") : t("关闭文件管理器", "Close file manager")} onClick={close}>×</button></header>
    {error && <p className="error-banner" role="alert">{error}</p>}
    <label><span>{t("共享空间", "Shared space")}</span><select ref={spaceRef} value={spaceID} disabled={transferActive} onChange={event => { setSpaceID(event.target.value); setStartPath(""); }}>
      <option value="">{t("选择共享空间", "Select a shared space")}</option>
      {spaces.map(space => <option key={space.id} value={space.id}>{space.name} · {space.mountPath}</option>)}
    </select></label>
    {selectedSpace && (onSelect
      ? <FileBrowser key={spaceID} access={chooseAccess} title={selectedSpace.name} initialPath={browserStartPath}
        chooseFolder={{ files: Boolean(chooseFile), select: path => onSelect(spaceID, path || (buildVolume ? "/" : "")), cancel: onClose, focusRoot: () => spaceRef.current?.focus(), canSelect }} />
      : <FileBrowser key={spaceID} access={manageAccess} title={selectedSpace.name} initialPath={browserStartPath} onTransferActive={setTransferActive} menuContainer={() => dialogRef.current!} />)}
  </dialog>;
}
