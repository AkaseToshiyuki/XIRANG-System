import { pollWhileVisible } from "../lib/telemetry-polling";
import { CPUSharingNotice, poolWarning } from "../components/CPUSharingNotice";
import { nodeDisplayName } from "../lib/node-name";
import { FormEvent, useCallback, useEffect, useId, useState } from "react";
import { cancelBuild, cleanupBuilds, deleteBuild, downloadBuildSBOM, getBuildState, getNodes, submitBuild, updateBuildRetention, updateBuildRuntimeTargets } from "../api/client";
import type { BuildRetentionPolicy, BuildWorker, ClusterNode, NativeBuild } from "../api/contracts";
import { formatBytes, formatCoreCount, relativeTime } from "../lib/format";
import { childOf, parentOf } from "../lib/file-browser";
import { usePreferences } from "../app/preferences";
import { TextAreaField, TextField } from "../components/FormFields";
import { SharedFileManagerDialog, SharedPathPicker } from "../components/SharedPathPicker";

const initial = { name: "", application: "", variant: "", runtimeNodeIds: [] as string[], runtimeEntrypoint: "bin/app", runtimeRequirements: "{}", sourceSpaceId: "", sourcePath: "", architecture: "", builderArchitecture: "", workerId: "", crossCompile: false, command: "", artifactPath: "bin/app", outputSpaceId: "", outputPath: "builds/app", toolchain: "", cpu: "2", memoryGiB: "2", timeout: "1800" };

export function BuildsPage({ token, isAdmin }: { token: string; isAdmin: boolean }) {
  const { polling, t } = usePreferences();
  const [builds, setBuilds] = useState<NativeBuild[]>([]);
  const [workers, setWorkers] = useState<BuildWorker[]>([]);
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const [form, setForm] = useState(initial);
  const [showForm, setShowForm] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [actionID, setActionID] = useState("");
  const [retention, setRetention] = useState<BuildRetentionPolicy>({ maximumRecords: 500, maximumAgeSeconds: 30 * 86400, preserveSuccessfulBuilds: false });
  const [pathPicker, setPathPicker] = useState<"source" | "output" | "">("");
  const [showFiles, setShowFiles] = useState(false);
  const [targetDraft, setTargetDraft] = useState<Record<string, string[]>>({});

  const refresh = useCallback(async (signal?: AbortSignal) => {
    const [state, clusterNodes] = await Promise.all([getBuildState(token, isAdmin, signal), getNodes(token, signal)]);
    if (signal?.aborted) return;
    setBuilds(state.builds); setWorkers(state.workers); if (state.retention) setRetention(state.retention);
    setNodes(clusterNodes);
    setTargetDraft((current) => Object.fromEntries(state.builds.map((build) => [build.id, current[build.id] ?? build.artifact?.runtimeNodeIds ?? []])));
    if (state.workers[0]) setForm((current) => {
      const availableToolchains = [...new Set(state.workers.flatMap((worker) => worker.toolchains))];
      const toolchain = availableToolchains.includes(current.toolchain) ? current.toolchain : (availableToolchains[0] ?? "");
      const architecture = current.architecture || state.workers[0].architecture;
      return { ...current, architecture, builderArchitecture: current.builderArchitecture || state.workers[0].architecture, workerId: current.workerId || state.workers[0].id, toolchain, command: current.command || defaultBuildCommand(toolchain, architecture, state.workers[0]) };
    });
  }, [token, isAdmin]);

  useEffect(() => pollWhileVisible(async signal => {
    try { await refresh(signal); }
    catch (cause) { if (!signal.aborted) setError(cause instanceof Error ? cause.message : t("无法读取构建状态", "Unable to load builds")); return false; }
  }, polling), [refresh, polling, t]);

  async function submit(event: FormEvent) {
    event.preventDefault(); setBusy(true); setError("");
    try {
      if (form.application && (!form.variant || !form.outputSpaceId || form.runtimeNodeIds.length === 0)) throw new Error(t("应用构建必须填写变体、选择共享输出空间并映射至少一个运行节点", "Application builds require a variant, a shared output space, and at least one runtime node"));
      await submitBuild({
        name: form.name, sourceSpaceId: form.sourceSpaceId, sourcePath: form.sourcePath,
        application: form.application, variant: form.variant, runtimeNodeIds: form.runtimeNodeIds, runtimeEntrypoint: form.runtimeEntrypoint, runtimeRequirements: parseRuntimeRequirements(form.runtimeRequirements),
        architecture: form.architecture, builderArchitecture: form.crossCompile ? form.builderArchitecture : form.architecture,
        workerId: form.workerId, crossCompile: form.crossCompile, steps: parseBuildSteps(form.command), outputPath: form.artifactPath, outputSpaceId: form.outputSpaceId, publishPath: form.outputPath,
        toolchain: form.toolchain, milliCpu: Number(form.cpu) * 1000, memoryBytes: Number(form.memoryGiB) * 1024 ** 3,
        timeoutSeconds: Number(form.timeout), environment: form.crossCompile && form.toolchain === "go" ? { GOOS: "linux", GOARCH: form.architecture } : {},
      }, token);
      setShowForm(false); setForm({ ...initial, architecture: workers[0]?.architecture ?? "", builderArchitecture: workers[0]?.architecture ?? "", workerId: workers[0]?.id ?? "" }); await refresh();
    } catch (cause) { setError(cause instanceof Error ? cause.message : t("构建提交失败", "Build submission failed")); }
    finally { setBusy(false); }
  }

  async function applyRetention() {
    setBusy(true); setError("");
    try { setRetention(await updateBuildRetention(retention, token)); }
    catch (cause) { setError(cause instanceof Error ? cause.message : t("无法保存保留策略", "Unable to save retention policy")); }
    finally { setBusy(false); }
  }

  async function downloadSBOM(build: NativeBuild) {
    if (!build.artifact?.sbomUri) return;
    setActionID(build.id); setError("");
    try {
      const blob = await downloadBuildSBOM(build.artifact.sbomUri, token);
      const url = URL.createObjectURL(blob);
      try {
        const anchor = document.createElement("a");
        anchor.href = url; anchor.download = `${build.id}.spdx.json`; anchor.click();
      } finally { URL.revokeObjectURL(url); }
    } catch (cause) { setError(cause instanceof Error ? cause.message : t("SBOM 下载失败", "SBOM download failed")); }
    finally { setActionID(""); }
  }

  async function cleanHistory() {
    if (!window.confirm(t("立即按照保留策略清理终态构建记录和对应编译产物？已启用永久保留时，成功构建不会被清理。", "Clean terminal build records and compiled outputs according to the retention policy now? Successful builds remain when permanent preservation is enabled."))) return;
    setBusy(true); setError("");
    try { await cleanupBuilds(token); await refresh(); }
    catch (cause) { setError(cause instanceof Error ? cause.message : t("构建历史清理失败", "Build cleanup failed")); }
    finally { setBusy(false); }
  }

  async function actOnBuild(build: NativeBuild, action: "cancel" | "delete") {
    const prompt = action === "cancel" ? t(`取消构建 ${build.recipe.name}？`, `Cancel build ${build.recipe.name}?`) : t(`删除构建 ${build.recipe.name} 的记录和编译产物？`, `Delete the record and compiled outputs for ${build.recipe.name}?`);
    if (!window.confirm(prompt)) return;
    setActionID(build.id); setError("");
    try { if (action === "cancel") await cancelBuild(build.id, token); else await deleteBuild(build.id, token); await refresh(); }
    catch (cause) { setError(cause instanceof Error ? cause.message : t("构建操作失败", "Build operation failed")); }
    finally { setActionID(""); }
  }

  async function saveRuntimeTargets(build: NativeBuild) {
    if (build.artifact?.routingApproved && !targetDraft[build.id]?.length &&
      !window.confirm(t(`下架 ${build.recipe.name}？`, `Unpublish ${build.recipe.name}?`))) return;
    setActionID(build.id); setError("");
    try { await updateBuildRuntimeTargets(build.id, targetDraft[build.id] ?? [], token); await refresh(); }
    catch (cause) { setError(cause instanceof Error ? cause.message : t("无法保存运行节点映射", "Unable to save runtime node mapping")); }
    finally { setActionID(""); }
  }

  const architectures = [...new Set(["amd64", "arm64", "riscv64", ...workers.flatMap((worker) => worker.toolchainCapabilities?.flatMap((item) => item.targetArchitectures) ?? [worker.architecture])])];
  const toolchains = [...new Set(workers.flatMap((worker) => worker.toolchains))];
  const builderArchitecture = form.crossCompile ? form.builderArchitecture : form.architecture;
  const eligibleWorkers = workers.filter((worker) => worker.ready && worker.architecture === builderArchitecture && supportsTarget(worker, form.toolchain, form.architecture));
  const compatibleRuntimeNodes = nodes.filter((node) => node.architecture === form.architecture && (node.roles?.includes("compute") ?? true));
  const nodesByWorkerID = new Map(nodes.map(node => [`agent:${node.id}`, node]));
  const workerName = (id: string) => {
    const node = nodesByWorkerID.get(id);
    return node ? nodeDisplayName(node) : id;
  };
  return <section>
    <header className="page-header"><div><h2>{t("原生构建", "Native builds")}</h2></div><button className="primary-button" disabled={!workers.some((worker) => worker.ready)} onClick={() => setShowForm((value) => !value)}>{showForm ? t("关闭配方", "Close recipe") : t("新建构建", "New build")}<span aria-hidden="true">+</span></button></header>
    {error && <p className="error-banner" role="alert">{error}</p>}
    <section className="build-worker-section"><header><h2>{t("构建节点与工具链能力", "Build nodes and toolchain capabilities")}</h2></header><div className="build-workers">{workers.map((worker) => <article key={worker.id}><i className={worker.ready ? "ready" : ""} /><div><span>{workerName(worker.id)}</span><strong>{worker.architecture}</strong>{workerMatrix(worker).map((item) => <small key={item.name}>{item.name}{item.version ? ` · ${item.version}` : ""}<b> → {item.targetArchitectures.join(" / ")}</b></small>)}</div><em>{worker.ready ? t("就绪", "Ready") : t("未就绪", "Not ready")}</em></article>)}</div></section>
    {isAdmin && <section className="build-retention"><header><div><h2>{t("构建保留策略", "Build retention policy")}</h2></div><button type="button" onClick={cleanHistory} disabled={busy}>{t("立即清理", "Clean now")}</button></header><div><label><span>{t("最多保留记录", "Maximum records")}</span><input type="number" min="1" max="1000" value={retention.maximumRecords} onChange={(event) => setRetention({ ...retention, maximumRecords: Number(event.target.value) })} /></label><label><span>{t("最长保留天数", "Maximum age in days")}</span><input type="number" min="1" max="3650" value={Math.round(retention.maximumAgeSeconds / 86400)} onChange={(event) => setRetention({ ...retention, maximumAgeSeconds: Number(event.target.value) * 86400 })} /></label><label className="build-retention-toggle"><input type="checkbox" checked={retention.preserveSuccessfulBuilds} onChange={(event) => setRetention({ ...retention, preserveSuccessfulBuilds: event.target.checked })} /><span><strong>{t("永久保留成功构建", "Preserve successful builds permanently")}</strong><small>{t("自动清理仍会移除过期的失败和取消记录", "Automatic cleanup still removes expired failed and canceled records")}</small></span></label><button className="primary-button" type="button" disabled={busy} onClick={applyRetention}>{t("保存策略", "Save policy")}</button></div></section>}
    {!workers.some((worker) => worker.ready) && <p className="form-notice">{t("暂无就绪的构建节点。请启用节点的原生构建服务并检查工具链。", "No build worker is ready. Enable a node’s native build service and check its toolchains.")}</p>}
    {showForm && <form className="build-form" onSubmit={submit}>
      <header><div><h2>{t("提交可验证源码", "Submit verifiable source")}</h2></div><button type="button" className="secondary-button" onClick={() => setShowFiles(true)}>{t("文件管理器", "File manager")}</button></header>
      <div><TextField required label={t("名称", "Name")} value={form.name} set={(value) => setForm({ ...form, name: value })} /><BuildPathField label={t("源码相对路径", "Source relative path")} value={form.sourcePath} set={(value) => setForm({ ...form, sourcePath: value })} browse={() => setPathPicker("source")} /></div>
      {isAdmin && <div><TextField label={t("应用名（如 gromacs）", "Application (for example gromacs)")} value={form.application} set={(value) => setForm({ ...form, application: value })} /><TextField label={t("构建变体（如 amd64-nvidia）", "Build variant (for example amd64-nvidia)")} value={form.variant} set={(value) => setForm({ ...form, variant: value })} /></div>}
      <div><BuildSelect label={t("目标架构", "Target architecture")} value={form.architecture} options={architectures} set={(value) => setForm({ ...form, architecture: value, command: defaultBuildCommand(form.toolchain, value, workers.find((worker) => worker.id === form.workerId)), ...(!form.crossCompile ? { builderArchitecture: value, workerId: "" } : {}) })} placeholder={t("请选择", "Select")} /><BuildSelect label={t("工具链", "Toolchain")} value={form.toolchain} options={toolchains} set={(value) => setForm({ ...form, toolchain: value, command: defaultBuildCommand(value, form.architecture, workers.find((worker) => worker.id === form.workerId)), workerId: "" })} placeholder={t("请选择", "Select")} /></div>
      <label className="build-cross-toggle"><input type="checkbox" checked={form.crossCompile} onChange={(event) => setForm({ ...form, crossCompile: event.target.checked, builderArchitecture: event.target.checked ? form.builderArchitecture || workers[0]?.architecture || "" : form.architecture, workerId: "" })} /><span><strong>{t("进行交叉编译", "Cross-compile")}</strong><small>{t("目标架构与执行编译的节点架构不同", "Target architecture differs from the node running the compiler")}</small></span></label>
      <div>{form.crossCompile && <BuildSelect label={t("编译机架构", "Builder architecture")} value={form.builderArchitecture} options={architectures.filter((arch) => workers.some((worker) => worker.architecture === arch))} set={(value) => setForm({ ...form, builderArchitecture: value, workerId: "" })} placeholder={t("请选择", "Select")} />}<BuildSelect label={t("执行节点", "Build node")} value={form.workerId} options={eligibleWorkers.map((worker) => worker.id)} optionLabel={workerName} set={(value) => setForm({ ...form, workerId: value })} placeholder={eligibleWorkers.length ? t("自动选择符合条件的节点", "Automatically select an eligible node") : t("没有符合条件的节点", "No eligible node")} required={false} /></div>
      <TextAreaField rows={4} required label={t("构建步骤（每行一个 argv 命令，不经 shell）", "Build steps (one argv command per line, no shell)")} value={form.command} set={(value) => setForm({ ...form, command: value })} />
      <div><TextField required label={t("构建产物相对路径", "Build artifact relative path")} value={form.artifactPath} set={(value) => setForm({ ...form, artifactPath: value })} /><BuildPathField label={t("共享输出相对路径", "Shared output relative path")} value={form.outputPath} set={(value) => setForm({ ...form, outputPath: value })} browse={() => setPathPicker("output")} /></div>
      {form.application && <fieldset className="build-runtime-targets"><legend>{t("运行时契约与节点映射", "Runtime contract and node mapping")}</legend><TextField required label={t("运行入口", "Runtime entrypoint")} value={form.runtimeEntrypoint} set={(value) => setForm({ ...form, runtimeEntrypoint: value })} /><TextAreaField rows={4} required label={t("额外运行时需求（JSON；版本可用 >=、<=、>、<）", "Additional runtime requirements (JSON; versions may use >=, <=, >, <)")} value={form.runtimeRequirements} set={(value) => setForm({ ...form, runtimeRequirements: value })} /><div className="build-node-options">{compatibleRuntimeNodes.map((node) => <label key={node.id}><input type="checkbox" checked={form.runtimeNodeIds.includes(node.id)} onChange={(event) => setForm({ ...form, runtimeNodeIds: event.target.checked ? [...form.runtimeNodeIds, node.id] : form.runtimeNodeIds.filter((id) => id !== node.id) })} /><span><strong>{nodeDisplayName(node)}</strong><small>{node.architecture} · {gpuSummary(node, t)}</small></span></label>)}</div></fieldset>}
      <CPUSharingNotice items={eligibleWorkers.filter((worker) => !form.workerId || form.workerId === worker.id)
        .flatMap((worker) => {
          const target = nodesByWorkerID.get(worker.id);
          return poolWarning(worker.cpuPlacement ?? target?.cpuPlacement, "build", Number(form.cpu) * 1000, worker.id, workerName(worker.id));
        })} />
      <div><TextField required label={t("CPU 核数", "CPU cores")} value={form.cpu} set={(value) => setForm({ ...form, cpu: value })} type="number" />
        <TextField required label={t("内存 (G)", "Memory (G)")} value={form.memoryGiB} set={(value) => setForm({ ...form, memoryGiB: value })} type="number" /><TextField required label={t("超时 (秒)", "Timeout (seconds)")} value={form.timeout} set={(value) => setForm({ ...form, timeout: value })} type="number" /></div>
      <button className="primary-button" disabled={busy}>{busy ? t("正在提交…", "Submitting…") : t("进入原生构建池", "Submit to native build pool")}<span aria-hidden="true">→</span></button>
    </form>}
    <header className="section-heading"><h2>{t("历史构建", "Historical builds")}</h2></header><div className="build-list">{builds.map((build) => <article key={build.id}>
      <header><span className={`build-state build-state--${build.status}`}>{build.status}</span><div><h2>{build.recipe.name}</h2><small>{build.id}{build.workerId && ` · ${workerName(build.workerId)}`}</small></div><div className="build-actions">{build.status === "running" && workers.find((worker) => worker.id === build.workerId)?.supportsCancellation && <button type="button" disabled={actionID === build.id} onClick={() => actOnBuild(build, "cancel")}>{t("取消", "Cancel")}</button>}{!build.artifact?.routingApproved && ["succeeded", "failed", "canceled"].includes(build.status) && <button className="danger-button" type="button" disabled={actionID === build.id} onClick={() => actOnBuild(build, "delete")}>{t("删除", "Delete")}</button>}<time>{relativeTime(build.createdAt)}</time></div></header>
      {build.registeredSoftware ? <div className="build-meta">
        <span><small>{t("Build 登记", "Build registration")}</small><strong>{build.recipe.architecture}</strong></span>
        <span><small>{t("版本", "Version")}</small><strong>{build.recipe.variant}</strong></span>
        <span><small>{t("入口文件", "Executable")}</small><strong>{build.recipe.sourcePath}</strong></span>
      </div> : <div className="build-meta"><span><small>{t("目标 / 构建架构", "Target / builder")}</small><strong>{build.recipe.architecture} / {build.recipe.builderArchitecture || build.recipe.architecture}</strong></span><span><small>{t("资源", "Resources")}</small><strong>{formatCoreCount(build.recipe.milliCpu)} {t("逻辑核心", "logical cores")} · {formatBytes(build.recipe.memoryBytes)}</strong></span><span><small>{t("工具链", "Toolchain")}</small><strong>{build.recipe.toolchain}</strong></span></div>}
      {!build.registeredSoftware && build.recipe.sourceSha256 && <div className="build-source-digest"><small>{t("控制节点固定的源码树 SHA-256", "Controller-pinned source tree SHA-256")}</small><code>{build.recipe.sourceSha256}</code></div>}
      {build.failure && <p className="form-error">{build.failure}</p>}
      {build.artifact?.sha256 && <div className="build-artifact"><div><span>{build.registeredSoftware ? t("已签名软件 · SHA-256", "Signed software · SHA-256") : t("已签名编译产物 · SHA-256", "Signed compiled output · SHA-256")}</span><code>{build.artifact.sha256}</code><details><summary>{t("任务提交所需的 URI 与 Ed25519 签名", "URI and Ed25519 signature for job submission")}</summary><small>URI</small><code>{build.artifact.uri}</code><small>SIGNATURE · BASE64</small><code>{build.artifact.signature}</code><small>PUBLIC KEY · BASE64</small><code>{build.artifact.publicKey}</code></details></div><strong>{build.artifact.abi}</strong>{build.artifact.sbomUri && <button className="secondary-button" type="button" disabled={actionID === build.id} onClick={() => downloadSBOM(build)}>SPDX SBOM <span aria-hidden="true">↓</span></button>}</div>}
      {isAdmin && build.artifact?.application && <details className="build-routing"><summary>{build.artifact.application} / {build.artifact.variant} · {t("运行节点映射", "Runtime node mapping")}</summary><div className="build-node-options">{nodes.filter((node) => node.architecture === build.artifact?.architecture).map((node) => <label key={node.id}><input type="checkbox" checked={(targetDraft[build.id] ?? []).includes(node.id)} onChange={(event) => setTargetDraft({ ...targetDraft, [build.id]: event.target.checked ? [...(targetDraft[build.id] ?? []), node.id] : (targetDraft[build.id] ?? []).filter((id) => id !== node.id) })} /><span><strong>{nodeDisplayName(node)}</strong><small>{node.architecture} · {gpuSummary(node, t)}</small></span></label>)}</div><button className="primary-button" type="button" disabled={actionID === build.id} onClick={() => saveRuntimeTargets(build)}>{t("保存映射", "Save mapping")}</button></details>}
      {build.logTail && <pre>{build.logTail}</pre>}
    </article>)}{builds.length === 0 && <div className="queue-empty"><strong>{t("尚无构建记录", "No build records yet")}</strong></div>}</div>
    {pathPicker && <SharedPathPicker token={token} isAdmin={isAdmin} output={pathPicker === "output"} initialSpaceID={pathPicker === "source" ? form.sourceSpaceId : form.outputSpaceId}
      initialPath={pathPicker === "source" ? form.sourcePath : parentOf(form.outputPath)}
      onClose={() => setPathPicker("")} onSelect={(spaceID, path) => {
        setForm(current => pathPicker === "source" ? { ...current, sourceSpaceId: spaceID, sourcePath: path }
          : { ...current, outputSpaceId: spaceID, outputPath: childOf(path === "/" ? "" : path, current.outputPath.split("/").pop() || "app") });
        setPathPicker("");
      }} />}
    {showFiles && <SharedFileManagerDialog token={token} isAdmin={isAdmin}
      initialSpaceID={form.sourceSpaceId || form.outputSpaceId}
      initialPath={form.sourceSpaceId ? form.sourcePath : form.outputSpaceId ? parentOf(form.outputPath) : ""}
      onClose={() => setShowFiles(false)} />}
  </section>;
}

export function parseRuntimeRequirements(value: string): Record<string, string> {
  const parsed: unknown = JSON.parse(value);
  if (!parsed || Array.isArray(parsed) || typeof parsed !== "object" || Object.values(parsed).some((item) => typeof item !== "string")) {
    throw new Error("Runtime requirements must be a JSON object whose values are strings");
  }
  return parsed as Record<string, string>;
}
function BuildPathField({ label, value, set, browse }: { label: string; value: string; set: (value: string) => void; browse: () => void }) { const id = useId(); return <div className="build-path-field"><label htmlFor={id}>{label}</label><div className="build-path-input"><input id={id} value={value} onChange={(event) => set(event.target.value)} required /><button type="button" onClick={browse} aria-label={label}>◇</button></div></div>; }
function BuildSelect({ label, value, options, optionLabel, set, placeholder = "Select", required = true }: { label: string; value: string; options: string[]; optionLabel?: (value: string) => string; set: (value: string) => void; placeholder?: string; required?: boolean }) { return <label><span>{label}</span><select value={value} onChange={(event) => set(event.target.value)} required={required}><option value="">{placeholder}</option>{options.map(option => <option value={option} key={option}>{optionLabel ? optionLabel(option) : option}</option>)}</select></label>; }
type WorkerToolchain = { name: string; version?: string; targetArchitectures: string[]; executables?: string[] };
function workerMatrix(worker: BuildWorker): WorkerToolchain[] { return worker.toolchainCapabilities?.length ? worker.toolchainCapabilities : worker.toolchains.map((name) => ({ name, targetArchitectures: [worker.architecture] })); }
function supportsTarget(worker: BuildWorker, toolchain: string, target: string) { return workerMatrix(worker).some((item) => item.name === toolchain && item.targetArchitectures.includes(target)); }
function gpuSummary(node: ClusterNode, t: (zh: string, en: string) => string) {
  const devices = Object.entries(node.capacity.devices ?? {}).filter(([name, quantity]) => quantity > 0 && /gpu/i.test(name));
  return devices.length ? devices.map(([name, quantity]) => `${name} × ${quantity}`).join(" · ") : t("仅 CPU", "CPU only");
}
function defaultBuildCommand(toolchain: string, target = "", worker?: BuildWorker) {
  if (toolchain === "cc" && worker && target !== worker.architecture) {
    const executable = workerMatrix(worker).find((item) => item.name === "cc")?.executables?.find((item) => item.startsWith(target === "arm64" ? "aarch64-" : target === "amd64" ? "x86_64-" : `${target}-`));
    if (executable) return `${executable} -O2 -o bin/app main.c`;
  }
  return ({ go: "go build -trimpath -o bin/app ./...", cc: "cc -O2 -o bin/app main.c", make: "make", cmake: "cmake -S . -B build\ncmake --build build --parallel", cargo: "cargo build --release" } as Record<string, string>)[toolchain] ?? "";
}

function parseBuildSteps(value: string): string[][] {
  return value.split(/\r?\n/).map((line) => line.trim()).filter(Boolean).map((line) => {
    const result: string[] = []; let token = ""; let quote = ""; let escaped = false;
    for (const character of line) {
      if (escaped) { token += character; escaped = false; continue; }
      if (character === "\\") { escaped = true; continue; }
      if (quote) { if (character === quote) quote = ""; else token += character; continue; }
      if (character === "\"" || character === "'") { quote = character; continue; }
      if (/\s/.test(character)) { if (token) { result.push(token); token = ""; } continue; }
      token += character;
    }
    if (escaped || quote) throw new Error(`Invalid quoting in build step: ${line}`);
    if (token) result.push(token);
    if (!result.length) throw new Error("Build step cannot be empty");
    return result;
  });
}
