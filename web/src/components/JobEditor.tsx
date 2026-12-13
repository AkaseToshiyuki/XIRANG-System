import { useEffect, useMemo, useState } from "react";
import { getNodes, getSharedStorage, getSoftware } from "../api/client";
import type { ClusterNode, Software } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { parentOf } from "../lib/file-browser";
import { availableLaunchers, launchers, mountedBuildNodes } from "../lib/jobLaunchers";
import { deviceCounts, rowValue, setRow, type JobScriptDraft } from "../lib/jobScript";
import { pollWhileVisible } from "../lib/telemetry-polling";
import { NumberField, TextAreaField, TextField } from "./FormFields";
import { SharedPathPicker } from "./SharedPathPicker";

type Props = { token: string; isAdmin: boolean; draft: JobScriptDraft; onChange: (next: JobScriptDraft) => void };

export function JobEditor({ token, isAdmin, draft, onChange }: Props) {
  const { polling, t } = usePreferences();
  const [software, setSoftware] = useState<Software[]>([]);
  const [mounted, setMounted] = useState(new Set<string>());
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const [catalogError, setCatalogError] = useState("");
  const [nodeError, setNodeError] = useState("");
  const [loading, setLoading] = useState(true);
  const [browse, setBrowse] = useState(false);
  const parallel = draft.mode === "parallel";
  const batch = draft.mode === "batch";
  const update = (patch: Partial<JobScriptDraft>) => onChange({ ...draft, ...patch });
  const field = (key: keyof JobScriptDraft) => ({ value: draft[key], set: (value: string) => update({ [key]: value }) });

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    getSoftware(token, signal).then(items => {
      if (!signal.aborted) { setSoftware(items); setCatalogError(""); }
    }).catch(error => {
      if (!signal.aborted) { setSoftware([]); setCatalogError(error.message); }
    }).finally(() => { if (!signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [token]);
  const needsMount = parallel && draft.source !== "artifact" && software.some(item => item.source === "registration" &&
    (draft.source === "name" ? item.application : item.selector) === draft.application);
  useEffect(() => {
    if (!parallel) return;
    return pollWhileVisible(async signal => {
      try {
        const [items, storage] = await Promise.all([getNodes(token, signal), needsMount ? getSharedStorage(token, signal) : undefined]);
        if (!signal.aborted) { setNodes(items); setMounted(mountedBuildNodes(storage?.items ?? [])); setNodeError(""); }
      } catch (cause) {
        if (!signal.aborted) { setNodes([]); setNodeError(cause instanceof Error ? cause.message : t("无法读取节点", "Unable to load nodes")); }
        return false;
      }
    }, polling);
  }, [parallel, needsMount, polling, t, token]);

  const { source, application, cpu, memory, architecture, devices, nodes: requestedNodes } = draft;
  const options = useMemo(() => parallel ? availableLaunchers({ source, application, cpu, memory, architecture, devices, nodes: requestedNodes }, software, nodes, mounted) : new Map<string, number>(),
    [parallel, software, nodes, mounted, source, application, cpu, memory, architecture, devices, requestedNodes]);
  const totalRanks = Number(requestedNodes) * Number(draft.tasksPerNode);
  const threads = rowValue(draft.environment, "OMP_NUM_THREADS");
  const gpus = Object.entries(deviceCounts(devices)).reduce((n, [key, count]) => n + (/\/gpu$/.test(key) || key === "xirang.io/drm-render" ? count : 0), 0);
  const versions = useMemo(() => software.map(item => <option value={item.selector} key={item.id}>{item.application} · {item.version} · {item.architecture}</option>), [software]);
  const missing = application && !software.some(item => item.selector === application);
  const modes = { single: t("单任务", "Single task"), batch: t("独立批量", "Independent batch"), parallel: t("联合计算 / MPI", "Parallel / MPI") };

  function changeMode(mode: JobScriptDraft["mode"]) {
    if (mode === draft.mode) return;
    update({
      mode, nodes: mode === "parallel" ? "2" : "1", tasksPerNode: "1", minNetworkMbps: "",
      launcher: mode === "parallel" ? "openmpi" : "native", batchSpace: "", batchFile: "", batchArg: "",
      batchNodes: mode === "batch" ? "1" : "", batchConcurrency: "", array: mode === "batch" ? "" : draft.array,
    });
  }

  return <div className="job-structured-editor job-workflow">
    <div className="workflow-modes" role="group" aria-label={t("作业类型", "Job type")}>
      {(Object.keys(modes) as JobScriptDraft["mode"][]).map(mode =>
        <button type="button" key={mode} aria-pressed={draft.mode === mode} onClick={() => changeMode(mode)}>{modes[mode]}</button>)}
    </div>
    <fieldset>
      <legend>{t("程序与数据", "Program and data")}</legend>
      <label><span>{t("程序来源", "Program source")}</span>
        <select value={source} onChange={event => update({ source: event.target.value as JobScriptDraft["source"], application: "" })}>
          <option value="library">{t("软件库", "Software library")}</option>
          <option value="name">{t("按应用名匹配", "Match by application name")}</option>
          <option value="artifact">{t("编译产物", "Compiled output")}</option>
        </select>
      </label>
      {source === "library" && <label><span>{t("软件与版本", "Software and version")}</span>
        <select required value={missing ? "" : application} onChange={event => update({ application: event.target.value })}>
          <option value="">{loading ? t("正在加载…", "Loading…") : missing ? t(`${application} 不可用`, `${application} unavailable`) : software.length ? t("选择软件版本", "Select a version") : t("暂无已发布的软件", "No published software")}</option>
          {versions}
        </select>
      </label>}
      {source === "name" && <TextField required label={t("应用名", "Application")} {...field("application")} />}
      <TextField label={t("工作目录（相对路径）", "Working directory (relative path)")} placeholder="results" pattern="(?!/|~|.*(?:^|/)\.\.(?:/|$)).+" {...field("workdir")} />
      {source === "library" && catalogError && <p role="alert" className="form-error">{catalogError}</p>}
      {source === "artifact" && <>
        <TextField required label="URI" {...field("artifact")} />
        <TextField required label="SHA-256" {...field("sha256")} />
        <TextField label={t("产物签名（Base64）", "Artifact signature (Base64)")} {...field("signature")} />
        <label><span>{t("架构", "Architecture")}</span><select value={architecture} onChange={event => update({ architecture: event.target.value })}>
          {[...new Set(["amd64", "arm64", "riscv64", "ppc64le", architecture])].map(arch => <option key={arch}>{arch}</option>)}
        </select></label>
        <TextField label="ABI" {...field("abi")} />
        <TextField required label={t("入口程序", "Entrypoint")} {...field("entrypoint")} />
      </>}
      <TextAreaField className="job-arguments" label={t("输入与参数（每行一个）", "Inputs and arguments (one per line)")} placeholder={"--input\n/shared/input.dat"} {...field("arguments")} />
    </fieldset>
    {batch && <fieldset>
      <legend>{t("批量清单", "Batch manifest")}</legend>
      <TextField required label={t("共享空间 ID", "Shared space ID")} {...field("batchSpace")} />
      <TextField required label={t("清单文件路径", "Manifest path")} {...field("batchFile")} />
      <button type="button" className="secondary-button" onClick={() => setBrowse(true)}>{t("选择清单文件", "Choose manifest")}</button>
      <TextField label={t("每项前置参数（如 -s）", "Per-item argument (for example -s)")} {...field("batchArg")} />
      <NumberField min={1} max={128} label={t("候选节点上限", "Maximum candidate nodes")} {...field("batchNodes")} />
      <NumberField required={false} min={1} max={1000} label={t("并发任务上限", "Maximum concurrent tasks")} {...field("batchConcurrency")} />
      <small>{t("清单每行一项，最多 1,000 项。各项使用独立工作目录。", "One item per line, up to 1,000. Each task has its own working directory.")}</small>
    </fieldset>}
    <fieldset>
      <legend>{batch ? t("每项资源", "Resources per task") : t("每节点资源", "Resources per node")}</legend>
      <TextField required label={t("逻辑 CPU 核心数", "Logical CPU cores")} inputMode="numeric" pattern="[0-9]+m?" {...field("cpu")} />
      <TextField required label={t("内存（如 4G）", "Memory (for example 4G)")} {...field("memory")} />
      <TextField label={t("时限", "Time limit")} placeholder="1h" {...field("timeout")} />
      {["nvidia.com/gpu", "amd.com/gpu"].map((key, i) =>
        <NumberField key={key} required={false} label={i ? "AMD GPU" : "NVIDIA GPU"} value={rowValue(devices, key)} placeholder="0"
          set={v => update({ devices: setRow(devices, key, Number(v) ? v : "") })} />)}
    </fieldset>
    {parallel && <fieldset>
      <legend>{t("并行布局", "Parallel layout")}</legend>
      <NumberField label={t("节点数", "Nodes")} min={1} max={128} {...field("nodes")} />
      <NumberField label={t("每节点进程数", "Ranks per node")} min={1} max={Math.min(256, Math.floor(4096 / (Number(requestedNodes) || 1)))} {...field("tasksPerNode")} />
      <NumberField required={false} label={t("每进程 OpenMP 线程数", "OpenMP threads per rank")} min={1} value={threads} placeholder={t("程序默认", "Program default")} set={v => update({ environment: setRow(draft.environment, "OMP_NUM_THREADS", v) })} />
      <label><span>{t("启动器", "Launcher")}</span><select required value={options.has(draft.launcher) ? draft.launcher : ""} onChange={event => update({ launcher: event.target.value })}>
        <option value="">{t("选择启动器", "Select launcher")}</option>
        {Object.entries(launchers).filter(([key]) => options.has(key)).map(([key, name]) => <option value={key} key={key}>{name} · {options.get(key)}</option>)}
        {options.has("native") && <option value="native">{t("原生多进程（无 MPI）", "Native processes (no MPI)")}</option>}
      </select></label>
      {nodeError ? <p role="alert" className="form-error">{nodeError}</p> :
        draft.launcher && !options.has(draft.launcher) ? <small role="status">{t(`${draft.launcher} 兼容节点不足，请检查程序和资源。`, `Too few compatible nodes for ${draft.launcher}. Check the program and resources.`)}</small> :
        !Object.keys(launchers).some(key => options.has(key)) && <small role="status">{t("没有满足当前条件的 MPI 后端", "No MPI backend matches this request")}</small>}
      {Number(threads) * Number(draft.tasksPerNode) > (cpu.endsWith("m") ? Number(cpu.slice(0, -1)) / 1000 : Number(cpu)) &&
        <small role="status">{t("每节点线程数超过申请的 CPU 核心数", "Threads per node exceed the requested CPU cores")}</small>}
    </fieldset>}
    <details>
      <summary>{t("高级选项", "Advanced options")}</summary>
      <fieldset>
        <legend>{t("调度参数", "Scheduling")}</legend>
        {isAdmin && <TextField label={t("项目", "Project")} {...field("project")} />}
        <TextField label={t("队列", "Queue")} {...field("queue")} />
        <TextField type="number" label={t("优先级", "Priority")} {...field("priority")} />
        <NumberField min={1} max={100} label={t("最大尝试次数", "Maximum attempts")} {...field("attempts")} />
        {!batch && <TextField label={t("任务数组（可选）", "Job array (optional)")} placeholder="0-15" {...field("array")} />}
        <TextAreaField label={t("依赖任务（每行一个）", "Dependencies (one per line)")} {...field("dependencies")} />
        <TextAreaField label={t("环境变量（名称=值）", "Environment (name=value)")} {...field("environment")} />
        <TextAreaField label={t("设备（名称=数量）", "Devices (name=quantity)")} {...field("devices")} />
        <NumberField required={false} label={t("节点间最低带宽（Mbit/s）", "Minimum inter-node bandwidth (Mbit/s)")} {...field("minNetworkMbps")} />
      </fieldset>
    </details>
    <output className="job-estimate">
      <strong>{batch ? t("每项", "Per task") : t("每节点", "Per node")}</strong>
      <span>CPU {cpu || "—"}</span><span>RAM {memory || "—"}</span><span>GPU {gpus}</span>
      {parallel && <><strong>{t("总进程数", "Total ranks")} · {totalRanks}</strong><span>{requestedNodes} × {draft.tasksPerNode}</span>
        <span>{t("每进程线程", "Threads per rank")} · {threads || t("程序默认", "Program default")}</span></>}
    </output>
    {browse && <SharedPathPicker token={token} isAdmin={isAdmin} chooseFile="manifest" initialSpaceID={draft.batchSpace} initialPath={parentOf(draft.batchFile)}
      onClose={() => setBrowse(false)} onSelect={(batchSpace, batchFile) => { update({ batchSpace, batchFile }); setBrowse(false); }} />}
  </div>;
}
