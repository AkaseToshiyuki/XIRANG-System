import type { ClusterNode } from "../api/contracts";

type NodeName = Pick<ClusterNode, "id" | "name" | "displayName">;
type NodeRole = NonNullable<ClusterNode["roles"]>[number];

export function nodeDisplayName(node: NodeName): string {
  return node.displayName?.trim() || node.name || node.id;
}

export function nodeDisplayNameByID(nodes: readonly NodeName[], id: string): string {
  const node = nodes.find((item) => item.id === id);
  return node ? nodeDisplayName(node) : id;
}

export function effectiveNodeRoles(node: Pick<ClusterNode, "roles">): NodeRole[] {
  return node.roles?.length ? node.roles : ["compute"];
}

export function nodeRoleLabel(role: NodeRole, t: (zh: string, en: string) => string): string {
  return t(({ management: "管理", compute: "计算", storage: "存储" })[role], ({ management: "Management", compute: "Compute", storage: "Storage" })[role]);
}

export function nodeDisplayStatus(node: Pick<ClusterNode, "status" | "pendingModeCommandId" | "maintenanceDrainRevision" | "capabilities">): string {
  if (node.status === "draining" && !node.pendingModeCommandId && node.maintenanceDrainRevision && node.capabilities?.includes("maintenance-drain-v1")) {
    return "drained";
  }
  return node.status;
}

export function nodeStatusLabel(status: string, t: (zh: string, en: string) => string): string {
  return t(({ ready: "就绪", pending_approval: "待审批", rejected: "已拒绝", cordoned: "已隔离", draining: "排空中", drained: "已排空", unreachable: "无法连接", offline: "离线" } as Record<string, string>)[status] ?? status, ({ ready: "Ready", pending_approval: "Pending approval", rejected: "Rejected", cordoned: "Cordoned", draining: "Draining", drained: "Drained", unreachable: "Unreachable", offline: "Offline" } as Record<string, string>)[status] ?? status);
}
