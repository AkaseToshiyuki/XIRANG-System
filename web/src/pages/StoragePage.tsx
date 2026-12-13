import { pollWhileVisible } from "../lib/telemetry-polling";
import { compareSharedSpaces } from "../lib/storage-order";
import { FileBrowser } from "../components/FileBrowser";
import { sharedAccess } from "../lib/file-browser";
import { effectiveNodeRoles, nodeDisplayName, nodeDisplayNameByID } from "../lib/node-name";
import { Dispatch, FormEvent, SetStateAction, useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  applySharedSpace, attachOwnerVolume,
  getNodes, getSharedStorage,
  unshareSharedSpace, updateSharedSpaceQuota,
} from "../api/client";
import type { ClusterNode, SharedSpace, SharedStorageSummary } from "../api/contracts";
import { formatBytes, relativeTime } from "../lib/format";
import { usePreferences } from "../app/preferences";

type TargetDraft = Pick<SharedSpace, "target" | "targetGroup" | "targetNodeIds">;
type SharedSpaceForm = { name: string; sourceNodeId: string; sourcePath: string; mountPath: string } & TargetDraft;
const initial: SharedSpaceForm = { name: "", sourceNodeId: "", sourcePath: "/srv/xirang/shared", mountPath: "/shared", target: "all", targetGroup: "", targetNodeIds: [] };
const noNodes: ClusterNode[] = [];

export function StoragePage({ token, isAdmin }: { token: string; isAdmin: boolean }) {
  const { polling, t } = usePreferences();
  const [adminNodes, setNodes] = useState<ClusterNode[]>();
  const nodes = adminNodes ?? noNodes;
  const [spaces, setSpaces] = useState<SharedSpace[]>([]);
  const [summary, setSummary] = useState<SharedStorageSummary>();
  const [pendingCapacity, setPendingCapacity] = useState<string[]>([]);
  const [storageLoaded, setStorageLoaded] = useState(false);
  const [storageError, setStorageError] = useState("");
  const [nodeError, setNodeError] = useState("");
  const storageRequest = useRef(0);
  const [form, setForm] = useState(initial);
  const [editing, setEditing] = useState<string | null>(null);
  const [ownerEditor, setOwnerEditor] = useState<string | null>(null);
  const [quotaEditor, setQuotaEditor] = useState<string | null>(null);
  const [targetDraft, setTargetDraft] = useState<TargetDraft>({ target: "all", targetGroup: "", targetNodeIds: [] });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const load = useCallback(async (signal?: AbortSignal) => {
    const request = ++storageRequest.current;
    const current = () => !signal?.aborted && storageRequest.current === request;
    try {
      const storage = await getSharedStorage(token, signal);
      if (!current()) return;
      setSpaces(storage.items);
      setSummary(storage.summary);
      setPendingCapacity(storage.pendingCapacitySpaceIds);
      setStorageLoaded(true);
      setStorageError("");
    } catch (cause) {
      if (current()) {
        setSummary(undefined);
        setPendingCapacity([]);
        setStorageError(cause instanceof Error ? cause.message : t("无法读取共享空间", "Unable to load shared storage"));
      }
      return false;
    }
  }, [t, token]);

  useEffect(() => pollWhileVisible(load, polling), [load, polling]);
  useEffect(() => {
    if (pendingCapacity.length === 0) return;
    const timer = window.setTimeout(() => {
      if (!document.hidden) void load();
    }, 2_000);
    return () => window.clearTimeout(timer);
  }, [load, pendingCapacity]);

  useEffect(() => {
    if (!isAdmin) return;
    return pollWhileVisible(async signal => {
      try {
        const nextNodes = await getNodes(token, signal);
        if (signal.aborted) return;
        setNodes(nextNodes);
        setNodeError("");
        setForm(current => current.sourceNodeId ? current : { ...current, sourceNodeId: nextNodes.find(node => effectiveNodeRoles(node).includes("storage"))?.id ?? "" });
      } catch (cause) {
        if (!signal.aborted) setNodeError(cause instanceof Error ? cause.message : t("无法读取存储节点", "Unable to load storage nodes"));
        return false;
      }
    }, polling);
  }, [isAdmin, polling, t, token]);

  const storageNodes = useMemo(() => nodes.filter(node => effectiveNodeRoles(node).includes("storage")), [nodes]);
  const pendingCapacitySet = useMemo(() => new Set(pendingCapacity), [pendingCapacity]);
  const groups = useMemo(() => [...new Set(nodes.map((node) => node.group).filter(Boolean) as string[])], [nodes]);

  const orderedSpaces = useMemo(() => [...spaces].sort(compareSharedSpaces), [spaces]);
  const sharedBuild = spaces.find((space) => space.purpose === "build" && space.quotaStatus === "shared");
  const sharedParent = sharedBuild && spaces.find((space) => space.id === sharedBuild.quotaSharedWith);
  async function submit(event: FormEvent) {
    event.preventDefault();
    setBusy(true);
    setError("");
    try {
      const created = await applySharedSpace(form, token);
      setSpaces((current) => [created, ...current.filter((item) => item.id !== created.id)]);
      setSummary(undefined);
      void load();
      setForm((current) => ({ ...initial, sourceNodeId: current.sourceNodeId }));
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("共享空间应用失败", "Unable to apply shared storage"));
    } finally {
      setBusy(false);
    }
  }

  function beginTargetEdit(space: SharedSpace) {
    setEditing(space.id);
    setTargetDraft({ target: space.target, targetGroup: space.targetGroup ?? "", targetNodeIds: space.targetNodeIds ?? [] });
  }

  async function saveTarget(space: SharedSpace) {
    setBusy(true);
    try {
      const updated = await applySharedSpace({ ...space, ...targetDraft }, token);
      setSpaces((current) => current.map((item) => item.id === updated.id ? updated : item));
      setEditing(null);
      void load();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("挂载范围更新失败", "Unable to update mount targets"));
    } finally {
      setBusy(false);
    }
  }

  async function enablePersonalDirectories(event: FormEvent<HTMLFormElement>, id: string) {
    event.preventDefault();
    const generation = String(new FormData(event.currentTarget).get("generation") ?? "").trim();
    setBusy(true);
    setError("");
    try {
      const updated = await attachOwnerVolume(id, generation, token);
      setSpaces(current => current.map(item => item.id === id ? updated : item));
      setOwnerEditor(null);
      void load();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("无法启用个人目录", "Unable to enable personal directories"));
    } finally {
      setBusy(false);
    }
  }

  async function remove(space: SharedSpace) {
    if (space.primary || space.id === "share_default" || space.purpose === "build") return;
    if (!window.confirm(t(`解除共享“${space.name}”？系统会撤销节点挂载与共享配置，但保留存储节点上的目录和文件。`, `Unshare “${space.name}”? XIRANG removes mounts and sharing configuration but keeps the source directory and files.`))) return;
    setBusy(true);
    try {
      await unshareSharedSpace(space.id, token);
      setSpaces((current) => current.filter((item) => item.id !== space.id));
      setSummary(undefined);
      void load();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("解除共享失败", "Unable to unshare"));
    } finally {
      setBusy(false);
    }
  }

  return <section>
    <header className="page-header"><div><h1>{t("共享空间", "Shared storage")}</h1></div></header>
    {error && <p className="error-banner" role="alert">{error}</p>}
    {storageError && <p className="error-banner" role="alert">{storageError}</p>}
    {nodeError && <p className="error-banner" role="alert">{nodeError}</p>}
    {summary && spaces.length > 0 && <div className="storage-capacity storage-summary" role="group" aria-label={t("共享存储汇总", "Shared storage summary")}>
      <span><small>{t("共享空间总用量", "Total shared storage used")}</small><strong>{formatBytes(summary.usedBytes)}</strong></span>
      <span><small>{t("磁盘剩余总量", "Total backing filesystem free")}</small><strong>{formatBytes(summary.availableBytes)}</strong></span>
      <span><small>{t("磁盘总容量", "Total backing filesystem capacity")}</small><strong>{formatBytes(summary.totalBytes)}</strong></span>
      {pendingCapacity.length > 0 && <em>{t("正在更新容量", "Updating capacity")}</em>}
      {summary.usedBytes === undefined && pendingCapacity.length === 0 && <em>{t("部分共享空间用量暂不可用", "Some shared storage usage is unavailable")}</em>}
      {summary.totalBytes === undefined && pendingCapacity.length === 0 && <em>{t("部分磁盘容量暂不可用", "Some backing filesystem capacity is unavailable")}</em>}
    </div>}
    {isAdmin && <form className="storage-form" onSubmit={submit}>
      <label><span>{t("名称", "Name")}</span><input required value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} placeholder={t("项目共享空间", "Project shared space")} /></label>
      <label><span>{t("存储节点", "Storage node")}</span><select required value={form.sourceNodeId} onChange={(event) => setForm({ ...form, sourceNodeId: event.target.value })}><option value="">{t("选择存储节点", "Select a storage node")}</option>{storageNodes.map((node) => <option value={node.id} key={node.id}>{nodeDisplayName(node)}</option>)}</select></label>
      <label><span>{t("存储节点路径", "Source path")}</span><input required value={form.sourcePath} onChange={(event) => setForm({ ...form, sourcePath: event.target.value })} /></label>
      <label><span>{t("节点挂载路径", "Mount path")}</span><input required value={form.mountPath} onChange={(event) => setForm({ ...form, mountPath: event.target.value })} /></label>
      <TargetFields draft={form} setDraft={setForm} nodes={nodes} groups={groups} />
      <div className="storage-form-actions"><span>{t("节点或分组成员变化后，挂载状态会自动同步。", "Mounts automatically follow node and group membership changes.")}</span><button className="primary-button" disabled={busy || storageNodes.length === 0}>{busy ? t("正在应用…", "Applying…") : t("创建并挂载", "Create and mount")}<span aria-hidden="true">→</span></button></div>
    </form>}
    {isAdmin && adminNodes && storageNodes.length === 0 && <p className="form-notice">{t("请先在“节点”页面为至少一个节点启用“存储”角色。", "Enable the storage role on at least one node first.")}</p>}
    <div className="storage-list">
      {orderedSpaces.map((space, index) => <article key={space.id} className="storage-card">
        <header><div><strong>{space.name}</strong><small>{space.sourcePath} → {space.mountPath}</small></div><b className={`storage-state storage-state--${space.status}`}>{space.status}</b></header>
        <p>{targetLabel(space, t)} · {space.purpose !== "build" && !space.ownerGeneration && <>{t("按文件记录归属", "File-level ownership")} · </>}{t("更新于", "Updated")} {relativeTime(space.updatedAt)}</p>
        <div className="storage-capacity">
          <span><small>{t("文件夹占用", "Folder used")}</small><strong>{formatBytes(space.directoryUsageObservedAt || (!summary && !space.ownerGeneration && space.capacityObservedAt && !space.capacityError) ? space.usedBytes : undefined)}</strong></span>
          <span><small>{t("所在磁盘剩余", "Filesystem free")}</small><strong>{formatBytes(space.availableBytes)}</strong></span>
          <span><small>{t("磁盘总容量", "Filesystem total")}</small><strong>{formatBytes(space.totalBytes)}</strong></span>
          {space.capacityError && <em title={space.capacityError}>{t("容量探测暂不可用", "Capacity probe unavailable")}</em>}
          {pendingCapacitySet.has(space.id) && <em>{t("正在更新容量", "Updating capacity")}</em>}
        </div>
        <SharedQuotaEditor space={space} token={token} isAdmin={isAdmin} editing={quotaEditor === space.id} onEdit={setQuotaEditor}
          peer={space.id === sharedBuild?.id ? sharedParent : space.id === sharedParent?.id ? sharedBuild : undefined}
          onUpdate={(updated) => {
            setSpaces((current) => current.map((item) => item.id === updated.id ? updated : item));
            void load();
          }} />
        {space.purpose === "build" && !isAdmin && <p>{t("共享程序 · 只读", "Shared software · read only")}</p>}
        {isAdmin && <div className="storage-target-actions">
          {space.id !== "share_default" && space.purpose !== "build" && !space.ownerGeneration && <button type="button" className="secondary-button" disabled={busy} onClick={() => setOwnerEditor(space.id)}>{t("启用个人目录", "Enable personal directories")}</button>}
          {space.id === "share_default" || space.purpose === "build" ? <span className="storage-system-badge">{space.purpose === "build" ? t("跟随主共享卷的挂载范围", "Uses the primary volume’s mount scope") : t("系统默认 · 自动挂载全部节点", "System default · all nodes")}</span> : <>
            <button className="secondary-button" type="button" onClick={() => beginTargetEdit(space)}>{t("编辑挂载范围", "Edit mount targets")}</button>
            {space.primary ? <span className="storage-system-badge">{t("主共享卷", "Primary shared volume")}</span> : <button className="danger-button" type="button" disabled={busy} onClick={() => void remove(space)}>{t("解除共享", "Unshare")}</button>}
          </>}
        </div>}
        {isAdmin && ownerEditor === space.id && !space.ownerGeneration && <form className="storage-target-editor" onSubmit={event => void enablePersonalDirectories(event, space.id)}>
          <label>{t("源节点准备完成后返回的卷标识", "Volume generation returned by source preparation")}<input className="mono" name="generation" required autoComplete="off" pattern="[0-9a-f]{32}" maxLength={32} /></label>
          <footer><button type="button" className="secondary-button" disabled={busy} onClick={() => setOwnerEditor(null)}>{t("取消", "Cancel")}</button><button type="submit" className="primary-button" disabled={busy}>{t("验证并启用", "Verify and enable")}</button></footer>
        </form>}
        {editing === space.id && <div className="storage-target-editor">
          <TargetFields draft={targetDraft} setDraft={setTargetDraft} nodes={nodes} groups={groups} />
          <footer><button type="button" className="secondary-button" onClick={() => setEditing(null)}>{t("取消", "Cancel")}</button><button type="button" className="primary-button" disabled={busy} onClick={() => void saveTarget(space)}>{t("保存并同步", "Save and reconcile")}<span aria-hidden="true">→</span></button></footer>
        </div>}
        {isAdmin && <div className="storage-results">{space.results?.map((result, index) => {
          const sourceExport = index === 0 && result.nodeId === space.sourceNodeId;
          return <span key={sourceExport ? "export" : `mount-${result.nodeId}`}>{nodeDisplayNameByID(nodes, result.nodeId)}{sourceExport && t("（导出）", " (export)")}：{result.status}{result.message && <small>{result.message}</small>}</span>;
        })}</div>}
        <SharedFileBrowser space={space} token={token} isAdmin={isAdmin} eager={index === 0} />
      </article>)}
      {!storageLoaded && !storageError && <div className="table-empty" role="status">{t("正在读取共享空间…", "Loading shared storage…")}</div>}
      {storageLoaded && !storageError && spaces.length === 0 && <div className="table-empty"><strong>{t("尚未配置共享空间", "No shared storage configured")}</strong><span>{isAdmin ? t("创建后可作为任务工作目录使用。", "Create one to use it as a task workspace.") : t("请联系管理员创建共享空间。", "Ask an administrator to create shared storage.")}</span></div>}
    </div>
  </section>;
}

function SharedQuotaEditor({ space, peer, token, isAdmin, editing, onEdit, onUpdate }: {
  space: SharedSpace; peer?: SharedSpace; token: string; isAdmin: boolean; editing: boolean;
  onEdit: (id: string | null) => void; onUpdate: (space: SharedSpace) => void;
}) {
  const { t } = usePreferences();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  const shared = space.quotaStatus === "shared";
  const confirmed = space.quotaStatus === "enforced" || shared && (space.quotaEnforcedBytes ?? 0) > 0;
  const observedUnlimited = shared || space.quotaStatus === "available" || space.quotaStatus === "unlimited";
  const quotaLabel = confirmed ? formatBytes(space.quotaEnforcedBytes ?? 0) : observedUnlimited ? t("不限", "Unlimited") : space.quotaStatus === "unsupported" ? t("不支持独立限额", "Independent quota unavailable") : t("状态待确认", "Status unavailable");

  async function save(event: FormEvent) {
    event.preventDefault();
    setError(""); setSaved(false);
    const value = Number(new FormData(event.currentTarget as HTMLFormElement).get("limit"));
    const bytes = Math.floor(value * 2 ** 30 / 1024) * 1024;
    if (!Number.isFinite(value) || value < 0 || !Number.isSafeInteger(bytes) || value > 0 && bytes === 0) {
      setError(t("请输入有效容量，0 表示不限。", "Enter a valid capacity; zero means unlimited.")); return;
    }
    if (bytes > 0 && space.availableBytes !== undefined && bytes > space.availableBytes) {
      setError(t("限额不能超过所在磁盘的剩余空间。", "The limit cannot exceed the filesystem's available space.")); return;
    }
    setBusy(true);
    try {
      const updated = await updateSharedSpaceQuota(space.id, bytes, token);
      onUpdate(updated); onEdit(null); setSaved(true);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("容量限额更新失败", "Unable to update capacity limit"));
    } finally { setBusy(false); }
  }

  return <section className="shared-quota" aria-label={t(`${space.name} 容量限额`, `${space.name} capacity limit`)}>
    <div className="shared-quota-summary"><span>{t("容量限额", "Capacity limit")} <strong>{quotaLabel}</strong></span>
      {confirmed && <span>{t("已生效", "Enforced")}</span>}
      {peer && <span>{t(`与 ${peer.name} 共用限额`, `Limit shared with ${peer.name}`)}</span>}
      {isAdmin && !editing && (!shared || peer) && <button type="button" className="secondary-button" onClick={() => { setSaved(false); setError(""); onEdit(shared && peer ? peer.id : space.id); }}>{shared ? t("设置共用限额", "Set shared limit") : t("设置限额", "Set limit")}</button>}
    </div>
    {editing && !shared && <form className="shared-quota-form" onSubmit={(event) => void save(event)}>
      <label><span>{t("容量 (GiB，0 为不限)", "Capacity (GiB, 0 for unlimited)")}</span><input type="number" min="0" step="any" required disabled={busy} name="limit" autoFocus defaultValue={(space.quotaEnforcedBytes ?? space.quotaBytes ?? 0) / 2 ** 30} /></label>
      <button className="primary-button" disabled={busy}>{busy ? t("正在应用…", "Applying…") : t("保存限额", "Save limit")}</button>
      <button type="button" className="secondary-button" disabled={busy} onClick={() => onEdit(null)}>{t("取消", "Cancel")}</button>
    </form>}
    {error && <p role="alert" className="error-banner">{error}</p>}
    {saved && <p role="status">{t("容量限额已更新", "Capacity limit updated")}</p>}
    {(space.quotaStatus === "unknown" || space.quotaStatus === "unsupported") && space.quotaError && <p className="form-notice">{space.quotaError === "cannot inspect project quota enforcement: function not implemented"
      ? t("当前文件系统或内核未提供项目配额。请检查文件系统特性和挂载选项。", "Project quotas are unavailable on this filesystem or kernel. Check filesystem features and mount options.")
      : space.quotaError}</p>}
  </section>;
}

function TargetFields<T extends TargetDraft>({ draft, setDraft, nodes, groups }: { draft: T; setDraft: Dispatch<SetStateAction<T>>; nodes: ClusterNode[]; groups: string[] }) {
  const { t } = usePreferences();
  return <>
    <label><span>{t("挂载范围", "Mount target")}</span><select value={draft.target} onChange={(event) => setDraft({ ...draft, target: event.target.value as T["target"] })}><option value="all">{t("全部节点（动态）", "All nodes (dynamic)")}</option><option value="group">{t("指定分组（动态）", "Node group (dynamic)")}</option><option value="nodes">{t("指定节点", "Selected nodes")}</option></select></label>
    {draft.target === "group" && <label><span>{t("节点分组", "Node group")}</span><select required value={draft.targetGroup ?? ""} onChange={(event) => setDraft({ ...draft, targetGroup: event.target.value })}><option value="">{t("选择分组", "Select a group")}</option>{groups.map((group) => <option key={group}>{group}</option>)}</select></label>}
    {draft.target === "nodes" && <fieldset><legend>{t("目标节点", "Target nodes")}</legend>{nodes.map((node) => <label key={node.id}><input type="checkbox" checked={(draft.targetNodeIds ?? []).includes(node.id)} onChange={(event) => setDraft({ ...draft, targetNodeIds: event.target.checked ? [...(draft.targetNodeIds ?? []), node.id] : (draft.targetNodeIds ?? []).filter((id) => id !== node.id) })} />{nodeDisplayName(node)}</label>)}</fieldset>}
  </>;
}

function SharedFileBrowser({ space, token, isAdmin, eager }: { space: SharedSpace; token: string; isAdmin: boolean; eager: boolean }) {
  const { t } = usePreferences();
  const panel = useRef<HTMLDivElement>(null);
  const [opened, setOpened] = useState(eager);
  const access = useMemo(() => sharedAccess(space.id, token, isAdmin, !!space.ownerGeneration, space.purpose === "build"), [space.id, token, isAdmin, space.ownerGeneration, space.purpose]);
  const title = t("文件管理器", "File manager");

  useEffect(() => {
    if (opened || !panel.current) return;
    if (eager || !("IntersectionObserver" in window)) {
      setOpened(true);
      return;
    }
    const observer = new IntersectionObserver(entries => {
      if (entries.some(entry => entry.isIntersecting)) setOpened(true);
    }, { rootMargin: "120px 0px" });
    observer.observe(panel.current);
    return () => observer.disconnect();
  }, [eager, opened]);

  return <div ref={panel} className="storage-files" tabIndex={-1}>
    {opened ? <FileBrowser key={[space.id, space.ownerGeneration, space.purpose, isAdmin].join(":")} access={access} title={title} /> : (
      <div className="file-browser storage-file-placeholder">
        <div className="file-heading"><button type="button" className="secondary-button" onClick={() => { panel.current?.focus({ preventScroll: true }); setOpened(true); }}>{title}</button></div>
      </div>
    )}
  </div>;
}

function targetLabel(space: SharedSpace, t: (zh: string, en: string) => string) {
  return space.target === "all" ? t("全部节点（动态）", "All nodes (dynamic)") : space.target === "group" ? `${t("动态分组", "Dynamic group")}：${space.targetGroup}` : t(`${space.targetNodeIds?.length ?? 0} 个指定节点`, `${space.targetNodeIds?.length ?? 0} selected nodes`);
}
