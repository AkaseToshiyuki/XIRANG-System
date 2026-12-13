import { FormEvent, useEffect, useMemo, useState } from "react";
import { getNodes, getSharedStorage, getSoftware, registerSoftware, updateBuildRuntimeTargets } from "../api/client";
import type { ClusterNode, Software } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { TextAreaField, TextField } from "../components/FormFields";
import { SharedPathPicker } from "../components/SharedPathPicker";
import { parentOf } from "../lib/file-browser";
import { readyCompute, mountedBuildNodes } from "../lib/jobLaunchers";
import type { JobSeed } from "../lib/jobScript";
import { nodeDisplayName } from "../lib/node-name";
import { BuildsPage, parseRuntimeRequirements } from "./BuildsPage";
import "./Workflows.css";

type Props = {
  token: string;
  isAdmin: boolean;
  canBuild: boolean;
  onCreateJob?: (seed: JobSeed) => void;
};

export function SoftwarePage({ token, isAdmin, canBuild, onCreateJob }: Props) {
  const { t } = usePreferences();
  const [advanced, setAdvanced] = useState(false);
  const [items, setItems] = useState<Software[]>([]);
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const [edit, setEdit] = useState<Software | "new">();
  const [query, setQuery] = useState("");
  const [error, setError] = useState("");
  const [refresh, setRefresh] = useState(0);
  const [loading, setLoading] = useState(true);
  const [limit, setLimit] = useState(30);
  const nodeNames = useMemo(() => new Map(nodes.map(node => [node.id, nodeDisplayName(node)])), [nodes]);

  useEffect(() => {
    if (advanced) return;
    const controller = new AbortController();
    const { signal } = controller;
    setLoading(true);
    setError("");
    getSoftware(token, signal).then(data => {
      if (!signal.aborted) setItems(data);
    }).catch(cause => {
      if (!signal.aborted) { setItems([]); setError(cause.message); }
    }).finally(() => { if (!signal.aborted) setLoading(false); });
    if (isAdmin) getNodes(token, signal).then(data => {
      if (!signal.aborted) setNodes(data);
    }).catch(cause => {
      if (!signal.aborted) { setNodes([]); setError(cause.message); }
    });
    return () => controller.abort();
  }, [advanced, refresh, token, isAdmin]);

  const filtered = useMemo(() => {
    const term = query.trim().toLowerCase();
    return items.filter(item => !term || [item.application, item.version, item.architecture, item.selector].some(v => v.toLowerCase().includes(term)));
  }, [items, query]);

  return <section>
    <header className="page-header jobs-header">
      <h1>{t("软件库", "Software library")}</h1>
      <div className="jobs-header-actions">
        {canBuild && <button type="button" className="secondary-button" onClick={() => setAdvanced(v => !v)}>{advanced ? t("返回软件库", "Back to library") : t("高级构建", "Advanced builds")}</button>}
        {!advanced && isAdmin && <button type="button" className="primary-button" onClick={() => setEdit(edit ? undefined : "new")}>{edit ? t("关闭编辑器", "Close editor") : t("从 Build 登记", "Register from Build")}</button>}
      </div>
    </header>
    {advanced && canBuild ? <BuildsPage token={token} isAdmin={isAdmin} /> : <>
      {error && <p role="alert" className="error-banner">{error}</p>}
      {isAdmin && edit && <SoftwareEditor key={edit === "new" ? "new" : edit.id} token={token} nodes={nodes} item={edit === "new" ? undefined : edit}
        onSaved={() => { setEdit(undefined); setQuery(""); setRefresh(v => v + 1); }} />}
      <div className="software-filter">
        <input type="search" placeholder={t("搜索软件、版本或架构", "Search software, version or architecture")} aria-label={t("搜索软件", "Search software")} value={query} onChange={event => { setQuery(event.target.value); setLimit(30); }} />
        <span>{t(`${filtered.length} 个版本`, `${filtered.length} versions`)}</span>
        <button type="button" className="secondary-button" disabled={loading} onClick={() => setRefresh(v => v + 1)}>{t("刷新", "Refresh")}</button>
      </div>
      <div className="software-list">
        {filtered.slice(0, limit).map(item => <article key={item.id}>
          <div><strong>{item.application}</strong><small>{item.version} · {item.architecture}</small></div>
          <div><span>{t(`${item.runtimeNodeIds.length} 个映射节点`, `${item.runtimeNodeIds.length} mapped nodes`)}</span>
            <small>{item.source === "registration" ? t("Build 登记", "Build registration") : t("原生构建", "Native build")}</small></div>
          <div className="software-actions">
            {isAdmin && <button type="button" className="secondary-button" disabled={Boolean(edit)} onClick={() => setEdit(item)}>{t("编辑映射", "Edit mapping")}</button>}
            {onCreateJob && <button type="button" className="primary-button" onClick={() => onCreateJob({ application: item.selector })}>{t("新建作业", "New job")}</button>}
          </div>
          <details><summary>{t("查看版本详情", "Version details")}</summary>
            <code>application = {item.selector}</code>
            {item.path && <code>Build/{item.path}</code>}
            <code>SHA-256 · {item.sha256}</code>
            <span>{item.runtimeNodeIds.map(id => nodeNames.get(id) || id).join(" · ")}</span>
            {item.runtimeRequirements && <code>{JSON.stringify(item.runtimeRequirements)}</code>}
            <time>{new Date(item.registeredAt).toLocaleString()}</time>
          </details>
        </article>)}
      </div>
      {loading && <p role="status">{t("正在读取软件库…", "Loading software…")}</p>}
      {!loading && !error && filtered.length === 0 && <div className="queue-empty"><strong>{query ? t("没有匹配的软件", "No matching software") : t("暂无已发布的软件", "No published software")}</strong></div>}
      {limit < filtered.length && <button type="button" className="secondary-button" onClick={() => setLimit(v => v + 30)}>{t("显示更多", "Show more")}</button>}
    </>}
  </section>;
}

function SoftwareEditor({ item, nodes, token, onSaved }: { item?: Software; nodes: ClusterNode[]; token: string; onSaved: () => void }) {
  const { t } = usePreferences();
  const [form, setForm] = useState({ application: "", version: "", path: "", architecture: item?.architecture || "amd64", sha256: "", requirements: "" });
  const [ids, setIds] = useState<string[]>(item?.runtimeNodeIds || []);
  const [browse, setBrowse] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [mounted, setMounted] = useState(new Set<string>());
  useEffect(() => {
    if (item?.source === "build") return;
    const controller = new AbortController();
    getSharedStorage(token, controller.signal).then(data => {
      if (!controller.signal.aborted) setMounted(mountedBuildNodes(data.items));
    }).catch(cause => { if (!controller.signal.aborted) setError(cause.message); });
    return () => controller.abort();
  }, [item, token]);
  const compatible = nodes.filter(node => node.architecture === form.architecture && readyCompute(node) && (item?.source === "build" || mounted.has(node.id)));
  const choices = new Map(compatible.map(node => [node.id, nodeDisplayName(node) + " · " + node.status]));
  for (const id of ids) if (!choices.has(id)) choices.set(id, id + " · " + t("不可用", "Unavailable"));
  const architectures = new Set(["amd64", "arm64", "riscv64", "ppc64le", ...nodes.map(node => node.architecture)]);

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (busy || (!item && !ids.length)) return;
    if (item && !ids.length && !window.confirm(t(`下架 ${item.application} ${item.version}？`, `Unpublish ${item.application} ${item.version}?`))) return;
    setBusy(true);
    setError("");
    try {
      if (item) await updateBuildRuntimeTargets(item.id, ids, token);
      else {
        const { requirements, sha256, ...fields } = form;
        let runtimeRequirements: Record<string, string> | undefined;
        try { if (requirements.trim()) runtimeRequirements = parseRuntimeRequirements(requirements); }
        catch { throw new Error(t("运行依赖必须是字符串键值组成的 JSON 对象", "Runtime requirements must be a JSON object of string pairs")); }
        await registerSoftware({ ...fields, sha256: sha256.trim() || undefined, runtimeRequirements, runtimeNodeIds: ids }, token);
      }
      onSaved();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("保存失败", "Save failed"));
    } finally { setBusy(false); }
  }

  return <form className="job-submit-panel job-structured-editor software-editor" onSubmit={submit}>
    {!item && <fieldset disabled={busy}>
      <legend>{t("从 Build 登记", "Register from Build")}</legend>
      <TextField required pattern="[a-zA-Z0-9][a-zA-Z0-9._+\-]{0,127}" label={t("应用名", "Application")} value={form.application} set={application => setForm({ ...form, application })} />
      <TextField required pattern="[a-zA-Z0-9][a-zA-Z0-9._+\-]{0,127}" label={t("版本", "Version")} value={form.version} set={version => setForm({ ...form, version })} />
      <label><span>{t("架构", "Architecture")}</span><select value={form.architecture} onChange={event => { setForm({ ...form, architecture: event.target.value }); setIds([]); }}>
        {[...architectures].map(arch => <option key={arch}>{arch}</option>)}
      </select></label>
      <TextField required label={t("Linux ELF 入口（相对 Build）", "Linux ELF executable relative to Build")} placeholder="app/1.0/bin/app" value={form.path} set={path => setForm({ ...form, path })} />
      <button type="button" className="secondary-button" onClick={() => setBrowse(true)}>{t("浏览 Build", "Browse Build")}</button>
      <TextField label={t("预期 SHA-256（可选）", "Expected SHA-256 (optional)")} pattern="[a-fA-F0-9]{64}" value={form.sha256} set={sha256 => setForm({ ...form, sha256 })} />
      <TextAreaField label={t("运行依赖（可选 JSON）", "Runtime requirements (optional JSON)")} placeholder='{"glibc":">=2.31"}' value={form.requirements} set={requirements => setForm({ ...form, requirements })} />
    </fieldset>}
    <fieldset disabled={busy}>
      <legend>{item && item.application + " " + item.version + " · "}{t("运行节点映射", "Runtime node mapping")}</legend>
      {[...choices].map(([id, name]) => <label key={id} className="node-choice"><input type="checkbox" checked={ids.includes(id)} onChange={event => setIds(event.target.checked ? [...ids, id] : ids.filter(v => v !== id))} />{name}</label>)}
      {!choices.size && <span>{t("没有已就绪并挂载软件的匹配节点", "No matching compute nodes with the required mount")}</span>}
    </fieldset>
    {error && <p role="alert" className="error-banner">{error}</p>}
    <button type="submit" className={item && !ids.length ? "danger-button" : "primary-button"} disabled={busy || (!item && !ids.length)}>{busy ? t("正在保存…", "Saving…") : item ? ids.length ? t("保存映射", "Save mapping") : t("下架版本", "Unpublish version") : t("登记软件", "Register software")}</button>
    {browse && <SharedPathPicker token={token} initialSpaceID="" initialPath={parentOf(form.path)} isAdmin chooseFile="build" onClose={() => setBrowse(false)} onSelect={(_, path) => { setForm({ ...form, path }); setBrowse(false); }} />}
  </form>;
}
