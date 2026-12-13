import { useState, type FormEvent } from "react";
import { ApiRequestError, updateManagedAccountEmail } from "../api/client";
import type { LocalUser } from "../api/contracts";
import { usePreferences } from "../app/preferences";

type Props = {
  user: LocalUser;
  token: string;
  disabled: boolean;
  onSaved: (updated: LocalUser) => void;
  onConflict: () => Promise<void>;
};

export function ManagedAccountEmail({ user, token, disabled, onSaved, onConflict }: Props) {
  const { t } = usePreferences();
  const [draft, setDraft] = useState<{ original: string; email: string } | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const address = user.email ?? "";

  async function save(event: FormEvent) {
    event.preventDefault();
    if (!draft || saving) return;
    setSaving(true);
    setError("");
    try {
      const updated = await updateManagedAccountEmail(user.id, draft.original, draft.email.trim(), token);
      onSaved(updated);
      setDraft(null);
    } catch (cause) {
      if (cause instanceof ApiRequestError && cause.status === 409) {
        try {
          await onConflict();
          setDraft(null);
          setError(t("账户已变更，请核对最新记录。", "The account changed. Review the latest record."));
        } catch {
          setError(t("无法读取最新账户信息，请重新载入。", "Unable to load the latest account. Reload and try again."));
        }
      } else {
        setError(t("无法保存邮箱，请检查地址并重试。", "Unable to save this email. Check the address and try again."));
      }
    } finally {
      setSaving(false);
    }
  }

  return <div className="managed-account-email">
    {draft && user.status !== "retired" ? <form onSubmit={save}>
      <label className="job-field">{t("账户邮箱", "Account email")}
        <input type="email" value={draft.email} maxLength={254} autoFocus disabled={saving}
          onChange={event => setDraft({ ...draft, email: event.target.value })} />
      </label>
      <small>{t("清空可移除邮箱。", "Leave blank to remove the email.")}</small>
      <div className="inline-actions">
        <button type="submit" className="primary-button" disabled={disabled || saving || draft.email.trim() === draft.original}>{t("保存邮箱", "Save email")}</button>
        <button type="button" disabled={saving} onClick={() => { setDraft(null); setError(""); }}>{t("取消", "Cancel")}</button>
      </div>
    </form> : <>
      <small>{address || t("未设置邮箱", "No email set")}</small>
      {address && <small>{user.emailVerified ? t("邮箱已验证", "Email verified") : t("邮箱待验证", "Email awaiting verification")}</small>}
      {user.status !== "retired" && <button type="button" disabled={disabled} onClick={() => { setDraft({ original: address, email: address }); setError(""); }}>{t("编辑邮箱", "Edit email")}</button>}
    </>}
    {error && <small role="alert">{error}</small>}
  </div>;
}
