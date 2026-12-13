import type { CPUPlacement, CPUPlacementWarning } from "../api/contracts";
import { usePreferences } from "../app/preferences";

export function poolWarning(sample: CPUPlacement | undefined, kind: "interactive" | "build", milliCpu: number, id: string, name: string): CPUPlacementWarning[] {
  const pool = sample?.[kind];
  const age = sample && Date.now() - Date.parse(sample.observedAt);
  if (!pool?.smt || age === undefined || !Number.isFinite(age) || age < -60_000 || age > 120_000 ||
    !(Math.min(milliCpu, pool.logicalCPUs * 1000) > pool.freePhysicalCores * 1000)) return [];
  return [{ nodeId: id, name, freePhysicalCores: pool.freePhysicalCores }];
}

export function CPUSharingNotice({ items }: { items: CPUPlacementWarning[] }) {
  const { t } = usePreferences();
  if (!items.length) return null;
  return <div className="status-warning" role="status">{items.map((item) =>
    <p key={item.nodeId}>{t(
      `${item.name} 当前有 ${item.freePhysicalCores} 个空闲物理核。在此节点运行将需要共享物理核，超线程可能降低任务性能。`,
      `${item.name} has ${item.freePhysicalCores} free physical ${item.freePhysicalCores === 1 ? "core" : "cores"}. Running here would share physical cores through SMT and may reduce performance.`,
    )}</p>)}</div>;
}
