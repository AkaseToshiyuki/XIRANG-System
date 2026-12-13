import type { Alert } from "../api/contracts";

export function isActiveAlert(alert: Alert): boolean {
  return alert.status === "firing" || alert.status === "acknowledged";
}

export function alertKindLabel(kind: Alert["kind"], t: (zh: string, en: string) => string): string {
  return t(({ interface_health: "网络接口", job_storage: "作业存储", group_storage: "用户组配额", node_storage: "节点空间" })[kind], ({ interface_health: "Network interface", job_storage: "Job storage", group_storage: "Group quota", node_storage: "Node storage" })[kind]);
}

// An older poll response must not undo a state transition already received by
// the event stream or by the operator's action response.
export function mergeAlerts(current: Alert[], updates: Alert[]): Alert[] {
  const result = new Map(current.map((alert) => [alert.id, alert]));
  for (const alert of updates) {
    const previous = result.get(alert.id);
    if (!previous || alert.revision >= previous.revision) result.set(alert.id, alert);
  }
  return [...result.values()];
}
