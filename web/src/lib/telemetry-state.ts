import type { ClusterNode, NodeResourceObservation } from "../api/contracts";
import { nodeStatusLabel } from "./node-name";

export interface NodeSample {
  node: ClusterNode;
  observations: NodeResourceObservation[];
}
type Translate = (zh: string, en: string) => string;

export function telemetryState({ node, observations }: NodeSample, now: number, failed: boolean, t: Translate) {
  if (["unreachable", "offline", "removed"].includes(node.status)) return nodeStatusLabel(node.status, t);
  const latest = observations[0];
  if (!latest || failed) return t("暂无采样", "No sample");
  const times = [latest.observedAt, latest.receivedAt || latest.observedAt];
  if (times.some((time) => {
    const age = now - Date.parse(time);
    return !Number.isFinite(age) || age < -30_000 || age > 180_000;
  })) return t("采样已过期", "Stale sample");
  return "";
}
