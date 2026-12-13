import { useSettingsPolicy } from "../lib/use-settings-policy";
import { FormEvent, useCallback, useState } from "react";
import { getStateArchive, setStateArchive } from "../api/client";
import type { StateArchive } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { formatBytes } from "../lib/format";

const gibibyte = 2 ** 30;
const maxGiB = (2n ** 63n - 1n) / BigInt(gibibyte);

export function StateArchiveForm({ token }: { token: string }) {
  const { language, t } = usePreferences();
  const [limit, setLimit] = useState("");
  const [space, setSpace] = useState("");
  const [directory, setDirectory] = useState("");

  const updateDraft = useCallback((value?: StateArchive) => {
    if (!value) return;
    if (!value?.status || !Number.isFinite(value.limitBytes) || !Number.isFinite(value.usedBytes) || !Number.isFinite(value.fileBytes) || !Number.isInteger(value.retentionDays)) {
      throw new Error("Invalid state archive response");
    }
    setLimit(String(value.limitBytes / gibibyte));
    setSpace(value.spaceId ?? "");
    setDirectory(value.directory ?? "");
  }, []);
  const { policy, busy, saved, error, setError, setSaved, request } = useSettingsPolicy(token, getStateArchive, updateDraft);

  const editable = policy && policy.status !== "unsupported" && !busy;
  const changed = policy && (limit !== String(policy.limitBytes / gibibyte) || space !== (policy.spaceId ?? "") || directory !== (policy.directory ?? ""));
  const spaces = policy?.spaces ?? [];
  const automatic = policy?.spaceId ? undefined : spaces.find(s => s.id === policy?.effectiveSpaceId);
  const labels = {
    ready: t("已就绪", "Ready"), archiving: t("归档中", "Archiving"), unconfigured: t("待选择共享卷", "Select a shared volume"),
    held: t("升级期间暂停", "Paused during upgrade"), unavailable: t("暂不可用", "Unavailable"), unsupported: t("当前存储模式不支持归档", "Unavailable for this storage mode"),
  };

  async function save(event: FormEvent) {
    event.preventDefault();
    if (!editable || !changed) return;
    if (!/^[0-9]+$/.test(limit) || BigInt(limit) < 1n || BigInt(limit) > maxGiB) {
      setError(t("请输入有效的正整数 GiB。", "Enter a valid positive whole number of GiB."));
      return;
    }
    if (directory && (directory.includes("\\") || directory.split("/").some(part => !part || part.startsWith(".")))) {
      setError(t("请填写相对目录，例如 history/main。", "Enter a relative directory such as history/main."));
      return;
    }
    await request(signal => setStateArchive(BigInt(limit) * BigInt(gibibyte), space, directory, token, signal));
  }

  return <form className="panel branding-form archive-form" aria-labelledby="state-archive-title" onSubmit={save}
    onChange={() => { setError(""); setSaved(false); }}>
    <h2 id="state-archive-title">{t("主状态库归档", "State database archive")}</h2>
    {policy && <>
      <p className="branding-help">{t(
        `按 UTC 日期自动归档超过 ${policy.retentionDays} 天的用量回执、共享存储计量和审计事件。接近容量上限时，优先归档较早的记录。`,
        `Usage receipts, shared storage measurements and audit events older than ${policy.retentionDays} days are archived by UTC date. As the database approaches its limit, the oldest eligible records move first.`
      )}</p>
      <dl className="log-retention-totals">
        <div><dt>{t("库内已用", "Database usage")}</dt><dd>{formatBytes(policy.usedBytes)} / {policy.limitBytes / gibibyte} GiB</dd></div>
        <div><dt>{t("数据库文件大小", "Database file size")}</dt><dd>{formatBytes(policy.fileBytes)}</dd></div>
        <div><dt>{t("归档状态", "Archive status")}</dt><dd>{labels[policy.status]}</dd></div>
        {policy.lastRunAt && <div><dt>{t("上次检查", "Last checked")}</dt><dd><time dateTime={policy.lastRunAt}>
          {new Date(policy.lastRunAt).toLocaleString(language === "zh" ? "zh-CN" : "en")}</time></dd></div>}
        {policy.lastArchivedAt && <div><dt>{t("最近归档", "Last archived")}</dt><dd><time dateTime={policy.lastArchivedAt}>
          {new Date(policy.lastArchivedAt).toLocaleString(language === "zh" ? "zh-CN" : "en")}</time></dd></div>}
      </dl>
      {policy.message && <p className={policy.status === "unavailable" ? "form-error" : "branding-help"}>{policy.message}</p>}
      {policy.status !== "unsupported" && <>
        <div className="policy-grid">
          <label className="job-field"><span>{t("主库容量上限（GiB）", "Database limit (GiB)")}</span>
            <input type="text" inputMode="numeric" pattern="[0-9]+" required disabled={!editable} value={limit} onChange={e => setLimit(e.target.value)} />
          </label>
          <label className="job-field"><span>{t("归档共享卷", "Archive volume")}</span>
            <select disabled={!editable} value={space} onChange={e => setSpace(e.target.value)}>
              <option value="">{automatic ? t(`自动（${automatic.name}）`, `Automatic (${automatic.name})`) : t("自动选择唯一共享卷", "Automatic (single volume)")}</option>
              {spaces.map(s => <option key={s.id} value={s.id}>{s.name}</option>)}
              {space && !spaces.some(s => s.id === space) && <option value={space}>{t(`不可用（${space}）`, `Unavailable (${space})`)}</option>}
            </select>
          </label>
        </div>
        <label className="job-field"><span>{t("归档子目录", "Archive subdirectory")}</span>
          <input type="text" disabled={!editable} value={directory} maxLength={512} aria-label={t("归档子目录", "Archive subdirectory")} aria-describedby="archive-directory-hint" onChange={e => setDirectory(e.target.value)} />
          <small className="archive-field-hint" id="archive-directory-hint">{t("相对于共享卷的私有归档目录。留空使用该目录。", "Relative to the volume’s private archive directory. Leave blank to use that directory.")}</small>
        </label>
      </>}
    </>}
    {busy && !policy && <p className="branding-help">{t("正在读取归档设置…", "Loading archive settings…")}</p>}
    {saved && <p role="status" className="form-notice">{t("归档设置已保存", "Archive settings saved")}</p>}
    {error && <p role="alert" className="form-error">{error}</p>}
    <div className="branding-actions">
      {policy?.status !== "unsupported" && <button type="submit" className="primary-button" disabled={!editable || !changed}>{t("保存归档设置", "Save archive settings")}</button>}
      <button type="button" className="text-button" disabled={busy} onClick={() => void request()}>{t("重新载入", "Reload")}</button>
    </div>
  </form>;
}
