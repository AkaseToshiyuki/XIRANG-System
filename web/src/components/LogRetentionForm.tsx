import { useSettingsPolicy } from "../lib/use-settings-policy";
import { FormEvent, useCallback, useState } from "react";
import { getLogRetention, setLogRetention } from "../api/client";
import type { LogRetention } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { formatBytes } from "../lib/format";

const gibibyte = 1024 ** 3;

export function LogRetentionForm({ token }: { token: string }) {
  const { t } = usePreferences();
  const [draft, setDraft] = useState("");

  const updateDraft = useCallback((policy?: LogRetention) => {
    if (!policy) { setDraft(""); return; }
    if (!Number.isInteger(policy.usedBytes) || policy.usedBytes < 0 || !Number.isInteger(policy.limitBytes) || policy.limitBytes < 0) {
      throw new Error("Invalid log retention response");
    }
    setDraft(String(policy.limitBytes / gibibyte));
  }, []);

  const { policy: current, busy, saved, error, setError, setSaved, request } = useSettingsPolicy(token, getLogRetention, updateDraft);

  async function save(event: FormEvent) {
    event.preventDefault();
    if (!current || busy || !/^\d+$/.test(draft)) return;
    const limit = BigInt(draft) * BigInt(gibibyte);
    if (limit === BigInt(current.limitBytes)) {
      setDraft(String(current.limitBytes / gibibyte));
      return;
    }
    if (limit > 0n && (current.limitBytes === 0 || limit < BigInt(current.limitBytes))) {
      if (!window.confirm(t(
        `将日志上限设为 ${draft} GiB？超出上限时，最早的日志将被永久删除。`,
        `Set the log limit to ${draft} GiB? If usage exceeds the limit, the oldest logs will be permanently deleted.`,
      ))) return;
    }
    await request(signal => setLogRetention(limit, token, signal));
  }

  return <form className="panel branding-form log-retention-form" onSubmit={save} aria-labelledby="log-retention-title">
    <h2 id="log-retention-title">{t("日志保留", "Log retention")}</h2>
    <p className="branding-help">{t("作业输出、构建输出和节点状态事件共用总容量上限。超出上限时，先删除最早的日志。", "Job output, build output and node health events share a total size limit. When usage exceeds it, the oldest logs are deleted first.")}</p>
    <dl className="log-retention-totals">
      <div><dt>{t("当前用量", "Current usage")}</dt><dd>{current ? formatBytes(current.usedBytes) : "—"}</dd></div>
      <div><dt>{t("当前上限", "Current limit")}</dt><dd>{current ? (current.limitBytes === 0 ? t("不限总容量", "No total limit") : (current.limitBytes / gibibyte) + " GiB") : "—"}</dd></div>
    </dl>
    <label className="job-field"><span>{t("上限（GiB，0 表示不限总容量）", "Limit (GiB, 0 for no total limit)")}</span>
      <input type="text" inputMode="numeric" pattern="[0-9]+" required disabled={busy || !current} value={draft}
        title={t("请输入整数，至少为 1 GiB，或输入 0 表示不限总容量", "Enter a whole number of at least 1 GiB, or 0 for no total limit")}
        onChange={e => { setDraft(e.target.value); setSaved(false); setError(""); }} />
    </label>
    {saved && <p role="status" className="form-notice">{t("日志保留上限已保存", "Log retention limit saved")}</p>}
    {error && <p role="alert" className="form-error">{error}</p>}
    <div className="branding-actions">
      <button type="submit" className="primary-button" disabled={busy || !current || draft === String(current.limitBytes / gibibyte)}>{t("保存上限", "Save limit")}</button>
      <button type="button" className="text-button" disabled={busy} onClick={() => void request()}>{t("重新载入", "Reload")}</button>
    </div>
  </form>;
}
