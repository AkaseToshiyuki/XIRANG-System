import { useEffect, useState } from "react";
import { ApiRequestError, getNodePower, getNodes, requestNodePower } from "../api/client";
import type { ClusterNode, NodePowerAction, NodePowerBatch, NodePowerRequest } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { nodeDisplayName, nodeDisplayNameByID, nodeDisplayStatus, nodeStatusLabel } from "../lib/node-name";
import { pollWhileVisible } from "../lib/telemetry-polling";

import { ConfirmClusterAction } from "./ConfirmClusterAction";

const receiptKey = "xirang.power.lastReceipt";

export function NodeHardwareControls({ token }: { token: string }) {
  const { t, polling } = usePreferences();
  const [nodeList, setNodeList] = useState<ClusterNode[] | null>(null);
  const [nodeError, setNodeError] = useState("");
  const nodes = nodeList ?? [];
  const [selected, setSelected] = useState<string[]>([]);
  const [draft, setDraft] = useState<NodePowerRequest | null>(null);
  const [busy, setBusy] = useState(false);
  const [batch, setBatch] = useState<NodePowerBatch | null>(null);
  const [receiptID, setReceiptID] = useState(() => { try { return sessionStorage.getItem(receiptKey) || ""; } catch { return ""; } });
  const [receiptError, setReceiptError] = useState("");
  const [submitError, setSubmitError] = useState("");
  const selectedSet = new Set(selected);
  const selectedIDs = nodes.filter((node) => selectedSet.has(node.id)).map((node) => node.id);
  const all = nodes.length > 0 && selectedIDs.length === nodes.length;
  const pending = !batch || batch.id !== receiptID || batch.targets.some((target) => target.status === "pending" || target.status === "waiting");

  useEffect(() => {
    return pollWhileVisible(async signal => {
      try {
        const items = await getNodes(token, signal);
        if (!signal.aborted) { setNodeList(items); setNodeError(""); }
      } catch (cause) {
        if (!signal.aborted) { setNodeList(null); setNodeError(String(cause)); }
      }
    }, polling);
  }, [token, polling]);

  useEffect(() => {
    if (!receiptID || !pending) return;
    const controller = new AbortController();
    let loading = false;
    const refresh = async () => {
      if (loading) return;
      loading = true;
      try {
        const value = await getNodePower(receiptID, token, controller.signal);
        if (!controller.signal.aborted) { setBatch(value); setReceiptError(""); }
      } catch (cause) {
        if (!controller.signal.aborted) {
          setReceiptError(String(cause));
          if (cause instanceof ApiRequestError && cause.status === 404) {
            setReceiptID("");
            try { sessionStorage.removeItem(receiptKey); } catch { /* Storage is optional. */ }
          }
        }
      } finally { loading = false; }
    };
    void refresh();
    const timer = window.setInterval(refresh, 2000);
    return () => { controller.abort(); window.clearInterval(timer); };
  }, [receiptID, pending, token]);


  useEffect(() => {
    if (window.location.hash === "#node-hardware") document.getElementById("node-hardware")?.scrollIntoView();
  }, []);

  function prepare(action: NodePowerAction) {
    setSubmitError("");
    setDraft({ action, requestId: crypto.randomUUID(), nodeIds: selectedIDs, confirmed: true });
  }

  async function submit() {
    if (!draft || busy) return;
    setBusy(true);
    setSubmitError("");
    try {
      const value = await requestNodePower(draft, token);
      setReceiptError("");
      setBatch(value);
      setReceiptID(value.id);
      try { sessionStorage.setItem(receiptKey, value.id); } catch { /* Receipt remains in memory. */ }
      setDraft(null);
      setSelected([]);
    } catch (cause) {
      const text = cause instanceof ApiRequestError && cause.status === 409
        ? t("所选节点已有电源请求，或请求内容已变更。", "A selected node has a recent power request or the request has changed.")
        : String(cause);
      setSubmitError(text);
      if (!(cause instanceof ApiRequestError) || cause.status >= 500) {
        // Recover a committed request even when the response was lost during shutdown.
        try { sessionStorage.setItem(receiptKey, draft.requestId); } catch { /* Storage is optional. */ }
        setReceiptID(draft.requestId);
      }
    } finally { setBusy(false); }
  }

  const label = (action: NodePowerAction) => action === "reboot" ? t("软重启", "Restart") : t("软关机", "Shut down");
  const reason = (code?: string) => {
    switch (code) {
      case "unavailable": return t("节点不可用", "Node unavailable");
      case "unsupported": return t("Agent 未启用电源控制", "Power control unavailable on Agent");
      case "stream_unavailable": return t("控制连接不可用", "Control stream unavailable");
      case "expired": return t("请求已过期", "Request expired");
      case "peer_unconfirmed": return t("其他节点未全部确认", "Other nodes have unconfirmed requests");
      case "journal_unavailable": return t("Agent 无法保存命令记录", "Agent could not save the command record");
      case "systemd_rejected": return t("systemd 拒绝请求", "systemd rejected the request");
      case "rejected": return t("Agent 拒绝请求", "Agent rejected the request");
      default: return "";
    }
  };
  const result = (status: NodePowerBatch["targets"][number]["status"]) => {
    switch (status) {
      case "scheduled": return t("systemd 已安排", "Scheduled by systemd");
      case "pending": return t("等待 Agent 回执", "Awaiting Agent receipt");
      case "waiting": return t("等待其他节点确认", "Waiting for other nodes");
      case "unknown": return t("结果未知", "Outcome unknown");
      case "skipped": return t("未发送", "Not sent");
      case "failed": return t("失败", "Failed");
    }
  };
  return <section className="node-hardware-controls" id="node-hardware" aria-labelledby="node-hardware-title">
    <div>
      <div className="panel-heading"><h2 id="node-hardware-title">{t("节点硬件管理", "Node hardware")}</h2><span>{t(`已选 ${selectedIDs.length} 个节点`, `${selectedIDs.length} nodes selected`)}</span></div>
      <div className="table-scroll"><table><thead><tr><th><input type="checkbox" aria-label={t("选择全部节点", "Select all nodes")} disabled={!nodes.length} checked={all} onChange={() => setSelected(all ? [] : nodes.map((node) => node.id))} /></th><th>{t("节点", "Node")}</th><th>{t("节点状态", "Node status")}</th><th>{t("电源控制", "Power control")}</th></tr></thead>
        <tbody>{nodes.map((node) => <tr key={node.id}>
          <td><input type="checkbox" aria-label={t(`选择 ${nodeDisplayName(node)}`, `Select ${nodeDisplayName(node)}`)} checked={selectedSet.has(node.id)} onChange={(event) => setSelected(event.target.checked ? [...selectedIDs, node.id] : selectedIDs.filter((id) => id !== node.id))} /></td>
          <td>{nodeDisplayName(node)}<small className="power-node-id">{node.id}</small></td><td>{nodeStatusLabel(nodeDisplayStatus(node), t)}</td><td>{node.capabilities?.includes("node-power-v1") ? t("支持", "Supported") : t("不可用", "Unavailable")}</td>
        </tr>)}</tbody></table></div>
      {nodeError ? <p role="alert" className="form-error">{nodeError}</p>
        : !nodeList ? <p role="status">{t("正在加载节点…", "Loading nodes…")}</p>
        : !nodes.length && <p>{t("暂无已接入节点。", "No enrolled nodes.")}</p>}
      <div className="branding-actions">{(["reboot", "poweroff"] as const).map((action) => <button key={action} type="button" className={action === "poweroff" ? "danger-button" : "secondary-button"} disabled={!selectedIDs.length || Boolean(draft)} onClick={() => prepare(action)}>{label(action)}</button>)}</div>
    </div>
    {receiptError && <p className="form-error" role="alert">{receiptError}</p>}
    {batch && <section className="hardware-receipt" aria-live="polite"><div className="panel-heading"><h2>{t("最近一次请求", "Last request")} · {label(batch.action)}</h2><time>{new Date(batch.createdAt).toLocaleString()}</time></div>
      <div className="table-scroll"><table><thead><tr><th>{t("节点", "Node")}</th><th>{t("回执", "Receipt")}</th></tr></thead><tbody>{batch.targets.map((target) => <tr key={target.nodeId}><td>{nodeDisplayNameByID(nodes, target.nodeId)}</td><td>{result(target.status)}{target.message && ` · ${reason(target.message)}`}</td></tr>)}</tbody></table></div>
    </section>}
    {draft && <ConfirmClusterAction title={draft.action === "reboot" ? t("确认软重启", "Confirm restart") : t("确认软关机", "Confirm shutdown")} action={label(draft.action)}
      busy={busy} error={submitError} onCancel={() => setDraft(null)} onConfirm={() => void submit()}>
      <p>{t("这些节点上的作业和终端会中断。", "Jobs and terminal sessions on these nodes will be interrupted.")}</p>
      <ul>{draft.nodeIds.map((id) => <li key={id}>{nodeDisplayNameByID(nodes, id)} <small>{id}</small></li>)}</ul>
    </ConfirmClusterAction>}
  </section>;
}
