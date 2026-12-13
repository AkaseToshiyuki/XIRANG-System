import type { Alert, ClusterNode, NodeHealthSnapshot } from "../api/contracts";
import { isActiveAlert } from "./alerts";
import { nodeDisplayStatus, nodeStatusLabel } from "./node-name";

export type NodeIndicator = { tone: "ready" | "warning" | "critical" | "offline" | "unknown"; label: string; detail: string };
type Translate = (zh: string, en: string) => string;

export function nodeIndicator(node: ClusterNode, snapshot: NodeHealthSnapshot | undefined, alerts: Alert[], t: Translate, complete = true, now = Date.now()): NodeIndicator {
  function indicator(tone: NodeIndicator["tone"], detail: string): NodeIndicator {
    const labels = { ready: t("可用", "Available"), warning: t("警告", "Warning"), critical: t("异常", "Critical"), offline: t("离线", "Offline"), unknown: t("待确认", "Unknown") };
    return { tone, label: labels[tone], detail };
  }
  const status = nodeStatusLabel(nodeDisplayStatus(node), t);
  if (node.status === "offline" || node.status === "removed") return indicator("offline", status);
  if (node.status === "unreachable" || node.status === "rejected") return indicator("critical", status);
  const active = alerts.filter(alert => alert.sourceNodeId === node.id && isActiveAlert(alert));
  const critical = active.find(alert => alert.severity === "critical");
  if (critical) return indicator("critical", critical.summary);
  const warnings: string[] = [];
  if (node.status !== "ready") warnings.push(status);
  if (node.pendingModeCommandId) warnings.push(t("节点模式切换中", "Node mode change pending"));
  if (node.managementPanelStatus?.startsWith("error:")) warnings.push(node.managementPanelStatus);
  for (const alert of active) if (alert.severity === "warning") warnings.push(alert.summary);
  if (snapshot) {
    const stale = [snapshot.observedAt, snapshot.receivedAt].some(value => {
      const age = now - Date.parse(value);
      return !Number.isFinite(age) || age < -30_000 || age > 180_000;
    });
    if (stale) warnings.push(t("硬件健康采样已过期", "Hardware health sample is stale"));
    else {
      for (const sensor of snapshot.sensors) {
        const status = sensor.status.trim().toLowerCase();
        const detail = t(`传感器：${sensor.name}`, `Sensor: ${sensor.name}`);
        if (["cr", "nr", "lcr", "ucr", "lnr", "unr", "critical", "non-recoverable", "lower critical", "upper critical"].includes(status) || (sensor.available && ((sensor.lowerCritical !== undefined && sensor.value <= sensor.lowerCritical) || (sensor.upperCritical !== undefined && sensor.value >= sensor.upperCritical)))) return indicator("critical", detail);
        if (["nc", "lnc", "unc", "warning", "non-critical", "lower non-critical", "upper non-critical"].includes(status)) warnings.push(detail);
      }
      for (const source of snapshot.sources) {
        if (source.status === "partial" || source.status === "unavailable") warnings.push(t(`${source.name} 采集${source.status === "partial" ? "不完整" : "不可用"}`, `${source.name} reporting ${source.status}`));
      }
    }
  }
  if (warnings.length) return indicator("warning", warnings.join(" · "));
  if (!complete) return indicator("unknown", t("等待健康和告警数据", "Awaiting health and alert data"));
  return indicator("ready", status);
}
