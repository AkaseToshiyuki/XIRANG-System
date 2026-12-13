import type { ResourceVector } from "../api/contracts";

export type JobSeed = Partial<Pick<JobScriptDraft, "application" | "cpu" | "memory" | "devices">>;

export function resourceSeed({ milliCpu, memoryBytes, devices }: ResourceVector): JobSeed {
  const memory = memoryBytes % 2 ** 30 === 0 ? memoryBytes / 2 ** 30 + "G" :
    memoryBytes % 2 ** 20 === 0 ? memoryBytes / 2 ** 20 + "M" : Math.ceil(memoryBytes / 1024) + "KiB";
  return {
    cpu: milliCpu % 1000 ? milliCpu + "m" : String(milliCpu / 1000),
    memory,
    devices: Object.entries(devices ?? {}).filter(([, count]) => count > 0).map(([key, count]) => key + "=" + count).join("\n"),
  };
}

export type JobScriptDraft = {
  mode: "single" | "batch" | "parallel";
  source: "library" | "name" | "artifact";
  project: string; queue: string; priority: string; attempts: string;
  application: string; artifact: string; sha256: string; signature: string; architecture: string; abi: string; entrypoint: string;
  cpu: string; memory: string; timeout: string; nodes: string; tasksPerNode: string; minNetworkMbps: string;
  launcher: string; workdir: string; array: string; arguments: string; dependencies: string;
  environment: string; devices: string; batchSpace: string; batchFile: string; batchArg: string; batchNodes: string; batchConcurrency: string;
};

export const emptyJobScriptDraft: JobScriptDraft = {
  mode: "single", source: "library",
  project: "default", queue: "default", priority: "0", attempts: "1", application: "", artifact: "", sha256: "", signature: "",
  architecture: "amd64", abi: "", entrypoint: "", cpu: "1", memory: "1G", timeout: "",
  nodes: "1", tasksPerNode: "1", minNetworkMbps: "", launcher: "native", workdir: "", array: "", arguments: "",
  dependencies: "", environment: "", devices: "", batchSpace: "", batchFile: "", batchArg: "", batchNodes: "", batchConcurrency: "",
};

export function parseJobScript(script: string): JobScriptDraft {
  const draft = { ...emptyJobScriptDraft };
  const args: string[] = [], dependencies: string[] = [], environment: string[] = [], devices: string[] = [];
  for (const source of script.split(/\r?\n/)) {
    const line = source.trim();
    if (!line || line.startsWith("#") || line.toUpperCase() === "XIRANG 1") continue;
    const separator = line.indexOf("=");
    if (separator < 1) throw new Error(`Invalid template line: ${source}`);
    const key = line.slice(0, separator).trim();
    const value = unquote(line.slice(separator + 1).trim());
    switch (key) {
      case "project": case "queue": case "priority": case "attempts": case "application": case "artifact": case "sha256": case "signature":
      case "architecture": case "abi": case "entrypoint": case "cpu": case "memory": case "timeout":
      case "nodes": case "launcher": case "workdir": case "array":
        draft[key] = value; break;
      case "min_network_mbps": draft.minNetworkMbps = value; break;
      case "tasks_per_node": draft.tasksPerNode = value; break;
      case "batch_space": draft.batchSpace = value; break;
      case "batch_file": draft.batchFile = value; break;
      case "batch_arg": draft.batchArg = value; break;
      case "batch_concurrency": draft.batchConcurrency = value; break;
      case "batch_nodes": draft.batchNodes = value; break;
      case "arg": args.push(value); break;
      case "depends": dependencies.push(value); break;
      default:
        if (key.startsWith("env.")) environment.push(`${key.slice(4)}=${value}`);
        else if (key.startsWith("device.")) devices.push(`${key.slice(7)}=${value}`);
        else throw new Error(`Unsupported template field: ${key}`);
    }
  }
  draft.arguments = args.join("\n"); draft.dependencies = dependencies.join("\n");
  draft.environment = environment.join("\n"); draft.devices = devices.join("\n");
  draft.launcher = draft.launcher.toLowerCase();
  draft.source = draft.application ? draft.application.includes("@build_") ? "library" : "name" : draft.artifact || draft.entrypoint || draft.sha256 ? "artifact" : "library";
  draft.mode = draft.batchSpace || draft.batchFile || draft.batchNodes || draft.batchArg || draft.batchConcurrency ? "batch" :
    Number(draft.nodes) > 1 || Number(draft.tasksPerNode) > 1 || draft.launcher !== "native" ? "parallel" : "single";
  return draft;
}

export function serializeJobScript(draft: JobScriptDraft): string {
  const lines = ["XIRANG 1"];
  const add = (key: string, value: string) => { if (value.trim()) lines.push(`${key} = ${value.trim()}`); };
  if (draft.project !== "default") add("project", draft.project);
  if (draft.queue !== "default") add("queue", draft.queue);
  if (draft.priority !== "0") add("priority", draft.priority);
  if (draft.attempts !== "1") add("attempts", draft.attempts);
  add("array", draft.array);
  for (const value of splitLines(draft.dependencies)) add("depends", value);
  if (draft.source !== "artifact") add("application", draft.application);
  else { add("artifact", draft.artifact); add("sha256", draft.sha256); add("signature", draft.signature); add("architecture", draft.architecture); add("abi", draft.abi); add("entrypoint", draft.entrypoint); }
  add("batch_space", draft.batchSpace); add("batch_file", draft.batchFile); add("batch_arg", draft.batchArg); add("batch_nodes", draft.batchNodes); add("batch_concurrency", draft.batchConcurrency);
  add("cpu", draft.cpu); add("memory", draft.memory); add("timeout", draft.timeout);
  add("min_network_mbps", draft.minNetworkMbps);
  if (draft.nodes !== "1") add("nodes", draft.nodes);
  if (draft.tasksPerNode !== "1") add("tasks_per_node", draft.tasksPerNode);
  if (draft.launcher !== "native") add("launcher", draft.launcher);
  add("workdir", draft.workdir);
  for (const value of splitLines(draft.environment)) { const [name, rest] = splitPair(value); if (name) add(`env.${name}`, rest); }
  for (const value of splitLines(draft.devices)) { const [name, rest] = splitPair(value); if (name) add(`device.${name}`, rest); }
  for (const value of splitLines(draft.arguments)) add("arg", value);
  return `${lines.join("\n")}\n`;
}

function splitLines(value: string) { return value.split(/\r?\n/).map((line) => line.trim()).filter(Boolean); }
function splitPair(value: string): [string, string] { const index = value.indexOf("="); return index < 1 ? [value.trim(), ""] : [value.slice(0, index).trim(), value.slice(index + 1).trim()]; }
function unquote(value: string) { return value.length > 1 && ((value.startsWith('"') && value.endsWith('"')) || (value.startsWith("'") && value.endsWith("'"))) ? value.slice(1, -1) : value; }

// Only send scheduling inputs to the preview endpoint. Arguments, manifests,
// paths and environment edits must not trigger repeated application resolution.
export function schedulingScript(script: string): string {
  const lines: string[] = [];
  const keys = new Set<string>();
  for (const source of script.split("\n")) {
    const line = source.trim();
    const separator = line.indexOf("=");
    if (separator < 1 || line.startsWith("#") || !line.slice(separator + 1).trim()) continue;
    const key = line.slice(0, separator).trim();
    if (!/^(application|artifact|sha256|signature|architecture|abi|entrypoint|cpu|memory|nodes|tasks_per_node|launcher|min_network_mbps|device\..+)$/.test(key)) continue;
    keys.add(key);
    lines.push(line);
  }
  if (!keys.has("cpu") || !keys.has("memory")) return "";
  if (!keys.has("application") && !["artifact", "sha256", "entrypoint", "architecture"].every(key => keys.has(key))) return "";
  return lines.join("\n");
}

export function rowValue(rows: string, key: string) {
  return splitLines(rows).map(splitPair).reverse().find(([name]) => name === key)?.[1] ?? "";
}

export function setRow(rows: string, key: string, value: string) {
  const next = splitLines(rows).filter(line => splitPair(line)[0] !== key);
  if (value) next.push(key + "=" + value);
  return next.join("\n");
}

export function deviceCounts(rows: string) {
  return Object.fromEntries(splitLines(rows).map(line => {
    const [key, count] = splitPair(line);
    return [key, Number(count)];
  })) as Record<string, number>;
}
