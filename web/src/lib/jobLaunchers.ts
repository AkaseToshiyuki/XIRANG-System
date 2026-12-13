import type { ClusterNode, SharedSpace, Software } from "../api/contracts";
import { deviceCounts, type JobScriptDraft } from "./jobScript";

export const launchers = { openmpi: "Open MPI", mpich: "MPICH", intelmpi: "Intel MPI" };

export function mountedBuildNodes(spaces: SharedSpace[]) {
  const build = spaces.find(space => space.purpose === "build" && ["active", "degraded"].includes(space.status));
  return new Set(build?.results?.filter(result => result.status === "mounted" ||
    (result.status === "available" && result.nodeId === build.sourceNodeId && build.mountPath === build.sourcePath)).map(result => result.nodeId));
}

export function readyCompute(node: ClusterNode) {
  return (!node.roles?.length || node.roles.includes("compute")) && node.status === "ready" && (!node.desiredStatus || node.desiredStatus === "ready") &&
    !node.removedAt && !!node.capabilities?.includes("cgroup-v2-executor-v1");
}

function requirementMet(actual: string | undefined, expression: string) {
  if (!actual) return false;
  const operator = expression.match(/^(>=|<=|>|<|=)/)?.[0] ?? "";
  const expected = expression.slice(operator.length);
  if (!operator || operator === "=") return actual === expected;
  const left = actual.match(/^\d+(?:\.\d+)*/)?.[0].split(".").map(Number);
  const right = expected.split(".").map(Number);
  if (!left) return false;
  for (let i = 0; i < Math.max(left.length, right.length); i++) {
    const diff = (left[i] ?? 0) - (right[i] ?? 0);
    if (diff) return operator.startsWith(">") ? diff > 0 : diff < 0;
  }
  return operator.endsWith("=");
}

const units: Record<string, number> = { KiB: 1024, M: 2 ** 20, MiB: 2 ** 20, G: 2 ** 30, GiB: 2 ** 30, T: 2 ** 40, TiB: 2 ** 40 };

export function availableLaunchers(draft: Pick<JobScriptDraft, "source" | "application" | "cpu" | "memory" | "architecture" | "devices" | "nodes">, software: Software[], nodes: ClusterNode[], mounted: Set<string>) {
  const targets = new Map<string, Software>();
  if (draft.source !== "artifact") for (const item of software) {
    if ((draft.source === "library" ? item.selector : item.application) !== draft.application) continue;
    for (const id of item.runtimeNodeIds) {
      if (item.source === "registration" && !mounted.has(id)) continue;
      if (!targets.has(id)) targets.set(id, item);
    }
  }
  const required = Number(draft.nodes);
  const cpu = draft.cpu.endsWith("m") ? Number(draft.cpu.slice(0, -1)) : Number(draft.cpu) * 1000;
  const match = draft.memory.trim().match(/^(\d+)\s*(KiB|MiB|GiB|TiB|M|G|T)$/);
  const memory = match ? Number(match[1]) * units[match[2]] : 0;
  const devices = Object.entries(deviceCounts(draft.devices));
  const counts = new Map<string, number>();
  for (const node of nodes) {
    const caps = node.capabilities;
    if (!readyCompute(node) || node.taints?.some(t => t.effect === "NoExecute" || t.effect === "NoSchedule") ||
      !caps?.includes("gang-assignment-v1")) continue;
    const capacity = node.allocatable ?? node.capacity;
    if (capacity.milliCpu < cpu || capacity.memoryBytes < memory || devices.some(([key, count]) =>
      (capacity.devices?.[key] ?? 0) < count || !caps.includes("device-resource-executor-v1") || !caps.includes("device-resource-executor-v1/" + key))) continue;
    const target = targets.get(node.id);
    if (draft.source === "artifact" ? node.architecture !== draft.architecture :
      !target || target.architecture !== node.architecture || Object.entries(target.runtimeRequirements ?? {}).some(([key, value]) =>
        !requirementMet(node.runtimeFacts?.[key], value))) continue;
    for (const name of ["native", ...Object.keys(launchers)]) {
      if (name === "native" || caps.includes("mpi-launch-v1/" + name)) counts.set(name, (counts.get(name) ?? 0) + 1);
    }
  }
  return new Map([...counts].filter(([, count]) => required > 0 && count >= required));
}
