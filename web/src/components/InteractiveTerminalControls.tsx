import { resourceSeed, type JobSeed } from "../lib/jobScript";
import { pollWhileVisible } from "../lib/telemetry-polling";
import { nodeDisplayName } from "../lib/node-name";
import { CPUSharingNotice, poolWarning } from "./CPUSharingNotice";
import { FormEvent, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ApiRequestError, checkTerminalQuota, type TerminalQuotaRequest, type TerminalQuotaResult, createInteractiveAllocation, getInteractiveAllocations, getInteractiveIdentities, getInteractiveWorkspaces, resizeInteractiveAllocation, stopInteractiveAllocation } from "../api/client";
import type { ClusterNode, InteractiveIdentity, InteractiveWorkspace, Job } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { formatBytes } from "../lib/format";
import { cpuTime, gpuDeviceHours, memoryGiBHours, usageNumber } from "../lib/accounting-units";

const initialDraft = { cpu: "1", memory: "1", hours: "1", gpu: "0", amdGPU: "0", storage: "1", exclusive: false, cores: "1" };
export function InteractiveTerminalControls({ token, node, onSelection, onCreateJob }: { onCreateJob?: (seed: JobSeed) => void; token: string; node?: ClusterNode; onSelection: (job: Job | null) => void }) {
  const { t, terminalPolling: polling } = usePreferences();
  const [identities, setIdentities] = useState<InteractiveIdentity[]>([]);
  const [jobs, setJobs] = useState<Job[]>([]);
  const [workspaces, setWorkspaces] = useState<InteractiveWorkspace[]>([]);
  const [draft, setDraft] = useState(initialDraft);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [editing, setEditing] = useState(false);
  const [error, setError] = useState("");
  const confirm = useRef<HTMLDialogElement>(null);
  const selection = useRef(onSelection);
  selection.current = onSelection;
  const [selectedID, setSelectedID] = useState<string | null>(null);
  const reads = useRef(0);
  const nodeJobs = jobs.filter((item) => item.nodeId === node?.id);
  const job = selectedID === "" ? null : nodeJobs.find((item) => item.id === selectedID) ?? nodeJobs[0] ?? null;
  const multi = Boolean(node?.capabilities?.includes("managed-interactive-multi-v1"));
  const binding = identities.find((item) => item.nodeId === node?.id && item.enabled);
  const supportsTerminal = Boolean(node?.capabilities?.includes("managed-interactive-v1"));
  const enabled = Boolean(binding && supportsTerminal);
  const extended = Boolean(node?.capabilities?.includes("managed-interactive-resources-v2"));
  const inventory = node?.interactiveResources;
  const freshInventory = Boolean(inventory && Date.now() - Date.parse(inventory.observedAt) < 120_000);
  const workspace = workspaces.find((item) => item.identity.nodeId === node?.id);
  const hasStorage = Boolean(workspace || binding && inventory?.storageOwners?.includes(binding.ownerId));
  const peer = nodeJobs.find((item) => item.id !== job?.id);
  const sharedLimit = peer?.interactive?.lease?.resources.ephemeralStorageBytes ?? peer?.task.resources.ephemeralStorageBytes ?? 0;
  const applied = job?.interactive?.lease;
  const resources = applied?.resources ?? job?.task.resources;
  const pending = job?.interactive?.resize;
  const availableAMD = inventory?.gpus?.filter((gpu) => gpu.uuid.startsWith("AMD-")).length ?? 0;
  const availableNVIDIA = (inventory?.gpus?.length ?? 0) - availableAMD;
  const assignedNVIDIA = resources?.devices?.["nvidia.com/gpu"] ?? 0;
  const assignedAMD = resources?.devices?.["amd.com/gpu"] ?? 0;
  const gpuCount = applied?.gpus?.length ?? (assignedNVIDIA + assignedAMD);
  const allocation = job?.interactive;
  const usage = allocation && (allocation.sequence > 0 || allocation.lastIntervalEnd && Date.parse(allocation.lastIntervalEnd) > 0) ? allocation.total : undefined;

  const load = useCallback(async (signal?: AbortSignal) => {
    const read = ++reads.current;
    try {
      const [bindings, active, spaces] = await Promise.all([getInteractiveIdentities(token, signal), getInteractiveAllocations(token, signal), extended ? getInteractiveWorkspaces(token, signal) : Promise.resolve([])]);
      if (signal?.aborted || reads.current !== read) return;
      setIdentities(bindings); setJobs(active); setWorkspaces(spaces); setError("");
    } catch (cause) { if (!signal?.aborted && reads.current === read) setError(cause instanceof Error ? cause.message : "Unable to load interactive workloads"); }
    finally { if (!signal?.aborted && reads.current === read) setLoading(false); }
  }, [token, extended]);

  useEffect(() => {
    setLoading(true); setJobs([]); setIdentities([]); setWorkspaces([]); setEditing(false);
    return () => selection.current(null);
  }, [load]);
  useEffect(() => pollWhileVisible(load, polling), [load, polling]);
  useEffect(() => {
    selection.current(job);
    if (job) setSelectedID(job.id);
  }, [job]);
  useEffect(() => { setEditing(false); confirm.current?.close(); }, [job?.id]);
  function choose(id: string) {
    setSelectedID(id);
    setEditing(false);
    setDraft({ ...initialDraft, storage: String((workspace?.limitBytes || 2 ** 30) / 2 ** 30) });
  }
  useEffect(() => { setEditing(false); setDraft(initialDraft); }, [node?.id]);
  useEffect(() => { if (!job && workspace) setDraft((current) => ({ ...current, storage: String(workspace.limitBytes / 2 ** 30) })); }, [workspace?.id, job?.id]);

  const request = useMemo((): TerminalQuotaRequest => {
    const devices: Record<string, number> = {};
    if (extended && Number(draft.gpu) > 0) devices["nvidia.com/gpu"] = Number(draft.gpu);
    if (extended && Number(draft.amdGPU) > 0) devices["amd.com/gpu"] = Number(draft.amdGPU);
    return { nodeId: node?.id ?? "", jobId: job?.id, timeoutSeconds: job ? undefined : Math.round(Number(draft.hours) * 3600),
      resources: { milliCpu: Math.round(Number(draft.cpu) * 1000), memoryBytes: Math.round(Number(draft.memory) * 2 ** 30),
      ephemeralStorageBytes: sharedLimit || (hasStorage ? Math.round(Number(draft.storage) * 2 ** 30 / 1024) * 1024 : 0),
      ...(Object.keys(devices).length ? { devices } : {}) }, exclusiveCores: extended && draft.exclusive ? Number(draft.cores) : 0 };
  }, [draft, extended, hasStorage, sharedLimit, node?.id, job?.id]);
  const checking = Boolean(enabled && (!job || editing) && request.resources.milliCpu > 0 && request.resources.memoryBytes > 0 && (job || Number(draft.hours) > 0));
  const [validation, setValidation] = useState<{ request: TerminalQuotaRequest; token: string; result?: TerminalQuotaResult; failure?: "capacity" | "unavailable" }>();
  useEffect(() => {
    if (!checking) return;
    async function check(signal: AbortSignal) {
      try {
        const result = await checkTerminalQuota(token, request, signal);
        if (!signal.aborted) setValidation({ request, token, result });
      } catch (cause) {
        if (!signal.aborted) setValidation({ request, token, failure: cause instanceof ApiRequestError && cause.status === 409 ? "capacity" : "unavailable" });

      }
    }
    return pollWhileVisible(check, polling, 150);
  }, [checking, request, token, polling]);
  const current = checking && validation?.request === request && validation.token === token ? validation : undefined;
  const quotaOK = current?.result?.allowed === true;
  const violation = current?.result?.violation;
  let quotaMessage = current?.failure === "capacity" ? t("当前可用资源无法满足申请。", "Available resources cannot satisfy this request.")
    : current?.failure ? t("暂时无法核对配额，请稍后重试。", "Unable to check the quota. Please try again shortly.") : "";
  if (violation) {
    const metrics: Record<string, [string, number, string]> = {
      cpu: ["CPU", 1000, t("核", "cores")], memory: [t("内存", "Memory"), 2 ** 30, "GiB"],
      storage: [t("存储", "Storage"), 2 ** 30, "GiB"], concurrency: [t("并发任务", "Concurrent jobs"), 1, ""],
      duration: [t("运行时间", "Runtime"), 3600, t("小时", "hours")],
      "nvidia.com/gpu": ["NVIDIA GPU", 1, ""], "amd.com/gpu": ["AMD GPU", 1, ""],
      "xirang.io/drm-render": [t("AMD 和通用 DRM 设备合计", "Combined AMD and generic DRM devices"), 1, ""],
    };
    const [name, divisor, unit] = metrics[violation.field] ?? [violation.field, 1, ""];
    const display = (value: number) => [Number((value / divisor).toFixed(4)), unit].filter((part) => part !== "").join(" ");
    const limit = display(violation.limit), total = display(violation.total);
    quotaMessage = t(`${name}上限为 ${limit}，本次申请后合计 ${total}。`, `${name} limit is ${limit}. This request would bring the total to ${total}.`);
  }
  function edit() {
    if (!job || !resources) return;
    const cores = inventory?.cores?.filter((core) => core.every((cpu) => applied?.cpus?.includes(cpu))).length ?? 0;
    setDraft({ ...initialDraft, cpu: String(resources.milliCpu / 1000), memory: String(resources.memoryBytes / 2 ** 30), gpu: String(assignedNVIDIA), amdGPU: String(assignedAMD),
      storage: String((resources.ephemeralStorageBytes || workspace?.limitBytes || 2 ** 30) / 2 ** 30), exclusive: Boolean(applied?.cpus?.length), cores: String(cores || 1) });
    setEditing(true);
  }
  async function submit(event: FormEvent) {
    event.preventDefault();
    if (busy || !node || !enabled || !quotaOK) return;
    setBusy(true); setError("");
    try {
      const input = { resources: request.resources, exclusiveCores: request.exclusiveCores };
      const result = job ? await resizeInteractiveAllocation(token, job.id, { ...input, previousRevision: job.interactive!.revision })
        : await createInteractiveAllocation(token, { ...input, nodeId: node.id, timeoutSeconds: Math.round(Number(draft.hours) * 3600) });
      reads.current++; setSelectedID(result.id);
      setJobs((current) => [result, ...current.filter((item) => item.id !== result.id)]); setEditing(false);
    } catch (cause) { setError(cause instanceof Error ? cause.message : "Unable to update compute workload"); }
    finally { setBusy(false); }
  }
  async function end() {
    if (!job || busy) return;
    confirm.current?.close(); setBusy(true); setError("");
    try { const result = await stopInteractiveAllocation(token, job.id); reads.current++; setJobs((current) => current.map((item) => item.id === result.id ? result : item)); }
    catch (cause) { setError(cause instanceof Error ? cause.message : "Unable to end workload"); }
    finally { setBusy(false); }
  }
  const fields = <>
    {extended && Boolean(inventory?.cores?.length) && <label><span>{t("CPU 分配", "CPU allocation")}</span><select value={draft.exclusive ? "exclusive" : "shared"} onChange={(event) => setDraft({ ...draft, exclusive: event.target.value === "exclusive" })}><option value="shared">{t("时间配额", "Time quota")}</option><option value="exclusive">{t("独占物理核", "Exclusive physical cores")}</option></select></label>}
    {draft.exclusive && extended ? <label><span>{t("独占物理核数", "Physical cores")}</span><input type="number" min="1" max={inventory?.cores?.length} step="1" required value={draft.cores} onChange={(event) => setDraft({ ...draft, cores: event.target.value })} /></label> :
      <label><span>{t("CPU 核数", "CPU cores")}</span><input type="number" min="0.1" max="1000" step="0.1" required value={draft.cpu} onChange={(event) => setDraft({ ...draft, cpu: event.target.value })} /></label>}
    <label><span>{t("内存 GiB", "Memory GiB")}</span><input type="number" min="0.0625" step="0.0625" required value={draft.memory} onChange={(event) => setDraft({ ...draft, memory: event.target.value })} /></label>
    {extended && (availableNVIDIA > 0 || assignedNVIDIA > 0) && <label><span>{availableAMD || assignedAMD ? t("NVIDIA GPU 数量", "NVIDIA GPUs") : t("GPU 数量", "GPUs")}</span><input type="number" min="0" max={Math.max(availableNVIDIA, assignedNVIDIA)} step="1" required value={draft.gpu} onChange={(event) => setDraft({ ...draft, gpu: event.target.value })} /></label>}
    {extended && (availableAMD > 0 || assignedAMD > 0) && <label><span>{t("AMD GPU 数量", "AMD GPUs")}</span><input type="number" min="0" max={Math.max(availableAMD, assignedAMD)} step="1" required value={draft.amdGPU} onChange={(event) => setDraft({ ...draft, amdGPU: event.target.value })} /></label>}
    {hasStorage && <label><span>{sharedLimit ? t("共享工作区配额 GiB", "Shared workspace quota GiB") : t("工作区配额 GiB", "Workspace quota GiB")}</span><input type="number" min="0.0625" step="0.0625" required disabled={sharedLimit > 0} value={sharedLimit ? sharedLimit / 2 ** 30 : draft.storage} onChange={(event) => setDraft({ ...draft, storage: event.target.value })} /></label>}
  </>;
  return <div className="interactive-controls">
    {multi && nodeJobs.length > 0 && <div className="interactive-resource-form">
      <label><span>{t("计算任务", "Compute workload")}</span>
        <select value={job?.id ?? ""} disabled={busy} onChange={(event) => choose(event.target.value)}>
          {nodeJobs.map((item) => <option key={item.id} value={item.id}>{new Date(item.createdAt).toLocaleTimeString()} · {item.id.slice(-8)}</option>)}
          {!job && <option value="">{t("新终端", "New terminal")}</option>}
        </select>
      </label>
      {job && <button type="button" className="secondary-button" disabled={busy} onClick={() => choose("")}>{t("新建终端", "New terminal")}</button>}
    </div>}
    {error && <p className="error-banner" role="alert">{error}</p>}
    {job ? <div className="interactive-workload">
      <div><strong>{t("计算终端", "Compute terminal")}</strong><span>{job.status === "canceling" ? t("结束中", "Ending") : pending ? t("正在调整资源", "Changing resources") : job.status === "orphaned" ? t("等待节点核对", "Awaiting node reconciliation") : job.status === "assigned" ? t("正在准备", "Preparing") : t("运行中", "Running")}</span></div>
      <dl><div><dt>CPU</dt><dd>{(resources?.milliCpu ?? 0) / 1000} {t("核", "cores")}{Boolean(applied?.cpus?.length) && t(" · 独占", " · Exclusive")}</dd></div>
        <div><dt>{t("内存", "Memory")}</dt><dd>{formatBytes(resources?.memoryBytes ?? 0)}</dd></div>
        <div><dt>GPU</dt><dd>{gpuCount} {t("张", gpuCount === 1 ? "GPU" : "GPUs")}</dd></div>
        <div><dt>{t("到期时间", "Expires")}</dt><dd>{new Date(job.interactive!.expiresAt).toLocaleString()}</dd></div>
        <div><dt>{t("CPU 用量", "CPU usage")}</dt><dd>{usage ? cpuTime(usage.cpuUsageMicros / 1e6, t) : "—"}</dd></div>
        <div><dt>{t("GPU 卡时", "GPU device-hours")}</dt><dd>{usage ? usageNumber(gpuDeviceHours(usage.gpuDeviceSeconds.whole, usage.gpuDeviceSeconds.nanofraction)) : "—"}</dd></div>
        <div><dt>{t("内存 GiB 时", "Memory GiB-hours")}</dt><dd>{usage ? usageNumber(memoryGiBHours(usage.memoryByteSeconds.whole, usage.memoryByteSeconds.nanofraction)) : "—"}</dd></div></dl>
      {pending && <p role="status">{t("目标：", "Target: ")}{pending.target.resources.milliCpu / 1000} CPU · {formatBytes(pending.target.resources.memoryBytes)} · {pending.target.gpus?.length ?? 0} GPU</p>}
      {job.interactive?.lastResize && !job.interactive.lastResize.applied && <p className="error-banner" role="alert">{t("调整未生效：", "Change was not applied: ")}{job.interactive.lastResize.reason}</p>}
      {job.interactive?.accountingGap && <span className="status-warning">{t("用量有缺测", "Usage has missing intervals")}</span>}
      {job.interactive?.lastIntervalEnd && Date.now() - Date.parse(job.interactive.lastIntervalEnd) > 15_000 && <span className="status-warning">{t("用量待更新", "Usage update pending")}</span>}
      {job.reason && <p role="status">{job.reason}</p>}
      {onCreateJob && resources && !editing && job.status === "running" && <button type="button" className="secondary-button" disabled={busy || Boolean(pending)} onClick={() => onCreateJob(resourceSeed(resources))}>{t("用当前资源新建作业", "New job with these resources")}</button>}
      {extended && !editing && <button className="secondary-button" disabled={busy || Boolean(pending) || job.status === "canceling" || !freshInventory} onClick={edit}>{t("调整资源", "Adjust resources")}</button>}
      {editing && <form className="interactive-resource-form" onSubmit={submit}>{fields}<button className="primary-button" disabled={busy || !quotaOK || Boolean(pending) || !freshInventory}>{t("应用调整", "Apply changes")}</button><button type="button" className="secondary-button" onClick={() => setEditing(false)}>{t("取消", "Cancel")}</button></form>}
      <button className="secondary-button" disabled={busy || job.status === "canceling"} onClick={() => confirm.current?.showModal()}>{t("结束任务", "End workload")}</button>
    </div> : loading ? <p role="status">{t("正在读取计算任务…", "Loading compute workloads…")}</p> : !node ? null : !supportsTerminal ? <p role="status">{t("此节点尚未启用计算终端。", "Compute terminals are not enabled on this node.")}</p> : !binding ? (error ? null : <p role="status">{t("此节点上的计算账户尚未就绪。", "Your compute account is not ready on this node.")}</p>) :
      <form className="interactive-resource-form" onSubmit={submit}>{fields}
        <label><span>{t("最长运行小时", "Maximum hours")}</span><input type="number" min="0.0166666667" step="any" required value={draft.hours} onChange={(event) => setDraft({ ...draft, hours: event.target.value })} /></label>
        <button className="primary-button" disabled={busy || !quotaOK || node?.status !== "ready" || extended && !freshInventory}>{busy ? t("正在申请…", "Reserving…") : t("创建计算任务", "Create compute workload")}</button>
      </form>}
    {node && !job && enabled && quotaOK && !request.exclusiveCores && <CPUSharingNotice items={poolWarning(node.cpuPlacement, "interactive", request.resources.milliCpu, node.id, nodeDisplayName(node))} />}
    {quotaMessage && <p className="error-banner" role="alert">{quotaMessage}</p>}
    {workspace && <div className="interactive-workspace"><strong>{t("工作区", "Workspace")}</strong><span>{workspace.usage.sequence ? formatBytes(workspace.bytes) : "—"} / {formatBytes(workspace.limitBytes)}</span><span>{workspace.activeJobId ? t("使用中", "In use") : t("已保留", "Retained")}</span>{workspace.usage.accountingGap && <span className="status-warning">{t("存储用量有缺测", "Storage usage has missing intervals")}</span>}{workspace.usage.lastIntervalEnd && <><time>{new Date(workspace.usage.lastIntervalEnd).toLocaleString()}</time>{Date.now() - Date.parse(workspace.usage.lastIntervalEnd) > 15_000 && <span className="status-warning">{t("存储用量待更新", "Storage usage update pending")}</span>}</>}</div>}
    {extended && !freshInventory && <span className="status-warning">{t("节点资源信息待更新", "Node resource information is stale")}</span>}
    <dialog ref={confirm} className="confirmation-dialog" aria-labelledby="end-interactive-title">
      <h2 id="end-interactive-title">{t("结束计算任务？", "End compute workload?")}</h2>
      <p>{t("将终止此任务的所有进程，包括后台程序。", "This will terminate every process in this workload, including background programs.")}</p>
      <footer><button className="secondary-button" onClick={() => confirm.current?.close()}>{t("取消", "Cancel")}</button><button className="primary-button" onClick={() => void end()}>{t("结束任务", "End workload")}</button></footer>
    </dialog>
  </div>;
}
