import { useEffect, useState } from "react";
import { getWebConsoleStatus, switchWebConsole } from "../api/client";
import type { WebConsoleAction, WebConsoleRelease, WebConsoleStatus } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { ConfirmClusterAction } from "./ConfirmClusterAction";

type Switch = { action: WebConsoleAction; target: WebConsoleRelease; revision: number };

export function WebConsoleUpdates({ token }: { token: string }) {
  const { t } = usePreferences();
  const [state, setState] = useState<WebConsoleStatus>();
  const [draft, setDraft] = useState<Switch>();
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [submitError, setSubmitError] = useState("");
  const [switched, setSwitched] = useState(false);

  async function refresh(signal?: AbortSignal) {
    setLoading(true);
    setError("");
    try {
      setState(await getWebConsoleStatus(token, signal));
    } catch (cause) {
      if (!signal?.aborted) setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }

  useEffect(() => {
    const controller = new AbortController();
    void refresh(controller.signal);
    return () => controller.abort();
  }, [token]);

  async function submit() {
    if (!draft || saving) return;
    setSaving(true);
    setSubmitError("");
    try {
      setState(await switchWebConsole(draft.action, draft.target.id, draft.revision, token));
      setSwitched(true);
      setDraft(undefined);
    } catch (cause) {
      setSubmitError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setSaving(false);
    }
  }

  function confirm(action: WebConsoleAction, target: WebConsoleRelease) {
    if (!state) return;
    setSwitched(false);
    setSubmitError("");
    setDraft({ action, target, revision: state.revision });
  }

  const activate = t("启用更新", "Activate update");
  const rollback = t("回滚界面", "Roll back console");
  const actionsDisabled = loading || !!error || !!draft;
  const statuses: Record<WebConsoleStatus["candidateStatus"], string> = {
    disabled: t("热更新不可用", "Live updates unavailable"),
    missing: t("暂无已暂存的更新包", "No staged update"),
    invalid: t("更新包验证失败", "Update verification failed"),
    incompatible: t("更新包与当前主控构建不兼容", "Update targets a different controller build"),
    asset_conflict: t("更新包的资源名称与现有文件冲突", "Update conflicts with an existing asset name"),
    active: t("暂存版本已启用", "Staged release is active"),
    retention_full: t("已达到保留版本上限", "Retained release limit reached"),
    ready: t("待启用", "Ready to activate"),
  };
  return <article className="panel web-console-updates">
    <h2>{t("管理网页热更新", "Web console updates")}</h2>
    {error && <p role="alert" className="form-error">{error}</p>}
    {switched && <p role="status" className="form-notice">{t("已切换。新打开或刷新的页面将使用当前版本。", "Release switched. New or refreshed pages will use the active release.")}</p>}
    {state ? <>
      <dl>
        <dt>{t("当前版本", "Active release")}</dt>
        <dd><ReleaseLabel release={state.active} /></dd>
        {state.enabled && <>
          <dt>{t("暂存更新", "Staged update")}</dt>
          <dd>{state.candidate && <ReleaseLabel release={state.candidate} />}{statuses[state.candidateStatus]}</dd>
          {state.previous && <><dt>{t("回滚目标", "Rollback target")}</dt><dd><ReleaseLabel release={state.previous} /></dd></>}
        </>}
      </dl>
      {!state.enabled && <p>{statuses.disabled}</p>}
    </> : loading && <p role="status">{t("正在读取更新状态…", "Reading update status…")}</p>}
    <div className="branding-actions">
      {state?.enabled && state.candidate && state.candidateStatus === "ready" &&
        <button type="button" className="primary-button" disabled={actionsDisabled} onClick={() => confirm("activate", state.candidate!)}>{activate}</button>}
      {state?.enabled && state.previous &&
        <button type="button" className="secondary-button" disabled={actionsDisabled} onClick={() => confirm("rollback", state.previous!)}>{rollback}</button>}
      <button type="button" className="text-button" disabled={loading || !!draft} onClick={() => { setSwitched(false); void refresh(); }}>{t("刷新更新状态", "Refresh update status")}</button>
    </div>
    {draft && <ConfirmClusterAction title={draft.action === "activate" ? activate : rollback} action={draft.action === "activate" ? activate : rollback} busy={saving} error={submitError} onCancel={() => setDraft(undefined)} onConfirm={() => void submit()}>
      <ReleaseLabel release={draft.target} />
      {draft.target.id !== "installed" && <code>{draft.target.id}</code>}
    </ConfirmClusterAction>}
  </article>;
}

function ReleaseLabel({ release }: { release: WebConsoleRelease }) {
  return <span className="web-console-release">{release.version} <code>{release.commit.slice(0, 12)}</code></span>;
}
