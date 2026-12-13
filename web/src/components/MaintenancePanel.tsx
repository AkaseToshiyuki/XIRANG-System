import { useEffect, useState } from "react";
import { getMaintenance, setMaintenance } from "../api/client";
import type { ClusterMaintenance } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { ConfirmClusterAction } from "./ConfirmClusterAction";
import { NodeHardwareControls } from "./NodeHardwareControls";

export function MaintenancePanel({ token }: { token: string }) {
  const { t } = usePreferences();
  const [state, setState] = useState<ClusterMaintenance | null>(null);
  const [draft, setDraft] = useState<ClusterMaintenance | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [submitError, setSubmitError] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    let timer: number;
    async function refresh() {
      try {
        const value = await getMaintenance(token, controller.signal);
        if (!controller.signal.aborted) {
          setState(previous => previous && previous.revision > value.revision ? previous : value);
          setError("");
        }
      } catch (cause) { if (!controller.signal.aborted) setError(String(cause)); }
      if (!controller.signal.aborted) timer = window.setTimeout(refresh, 2500);
    }
    void refresh();
    return () => { controller.abort(); clearTimeout(timer); };
  }, [token]);
  async function submit() {
    if (!draft || busy) return;
    setBusy(true); setSubmitError("");
    try {
      setState(await setMaintenance(!draft.active, draft.revision, token));
      setDraft(null);
    } catch (cause) { setSubmitError(String(cause)); }
    finally { setBusy(false); }
  }
  const enter = t("进入维护模式", "Enter maintenance");
  const exit = t("退出维护模式", "Exit maintenance");
  const p = state?.progress;
  const drained = !!p && !p.issue && !p.jobs && !p.builds && !p.pendingNodes.length;
  return <article className="panel maintenance-panel">
    <h2>{t("集群维护模式", "Cluster maintenance")}</h2>
    {error && <p role="alert" className="form-error">{error}</p>}
    {state && <>
      <p role="status">{error ? t("状态待更新", "Awaiting status") : state.active ? drained ? t("维护中 · 节点已排空", "Maintenance · nodes drained") : t("维护中 · 正在排空节点", "Maintenance · draining nodes") : state.restoring ? t("正在恢复节点调度", "Restoring node scheduling") : t("正常调度", "Scheduling enabled")}</p>
      {p && (state.active || state.restoring) && <div>
        {state.active && <p>{t("待结束作业与计算终端", "Outstanding jobs and compute terminals")} · {p.jobs}　{t("待结束构建", "Outstanding builds")} · {p.builds}</p>}
        {p.pendingNodes.length > 0 && <p>{t("等待节点确认", "Awaiting nodes")} · {p.pendingNodes.join(", ")}</p>}
        {p.issue && <p className="form-error">{p.issue}</p>}
      </div>}
      <button type="button" className={state.active ? "secondary-button" : "danger-button"} disabled={!!draft || !!error} onClick={() => { setDraft(state); setSubmitError(""); }}>{state.active ? exit : enter}</button>
    </>}
    <NodeHardwareControls token={token} />
    {draft && <ConfirmClusterAction title={draft.active ? exit : enter} action={draft.active ? exit : enter} busy={busy} error={submitError} onCancel={() => setDraft(null)} onConfirm={() => void submit()}>
      <p>{draft.active ? t("恢复接收新任务，并将节点恢复到维护前的调度状态。", "Accept new work and restore nodes to their previous scheduling mode.") : t("立即取消全部排队和运行的作业、计算终端及构建。集群将停止接收新任务，直到管理员退出维护模式。", "Cancel all queued and running jobs, compute terminals and builds. New work is blocked until an administrator exits maintenance.")}</p>
    </ConfirmClusterAction>}
  </article>;
}
