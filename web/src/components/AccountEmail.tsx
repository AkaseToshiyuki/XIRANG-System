import { useEffect, useState, type FormEvent } from "react";
import { forgotPassword, getAccountEmail, resetPassword, saveAccountEmail, verifyAccountEmail } from "../api/client";
import { usePreferences } from "../app/preferences";

export function EmailChallengeForm({ mode, preset = "", onComplete }: { mode: "verify" | "forgot"; preset?: string; onComplete?: () => void }) {
  const { t } = usePreferences();
  const [username, setUsername] = useState(preset);
  const [email, setEmail] = useState("");
  const [code, setCode] = useState("");
  const [password, setPassword] = useState("");
  const [reset, setReset] = useState(false);
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  async function submit(e: FormEvent) {
    e.preventDefault(); setBusy(true); setError(""); setNotice("");
    try {
      if (mode === "verify") {
        await verifyAccountEmail(username, code.trim()); setDone(true); setCode("");
        setNotice(t("邮箱已验证。", "Email verified.")); onComplete?.();
      } else if (reset) {
        await resetPassword(username, code.trim(), password); setPassword(""); setCode(""); setDone(true);
        setNotice(t("密码已更新，请使用新密码登录。", "Password updated. Sign in with the new password."));
      } else {
        await forgotPassword(username, email); setReset(true);
        setNotice(t("如果账户与已验证邮箱匹配，重置码将发送到该邮箱。", "If the account and verified email match, a reset code will be sent."));
      }
    } catch { setError(t("操作失败，请检查输入和验证码有效期。", "Request failed. Check the details and code expiry.")); }
    finally { setBusy(false); }
  }
  return <form className="branding-form" onSubmit={submit}>
    <h2>{mode === "verify" ? t("验证邮箱", "Verify email") : t("重置密码", "Reset password")}</h2>
    {!done && <>
      <label className="job-field">{t("用户名", "Username")}<input required maxLength={64} value={username} readOnly={!!preset} onChange={e => setUsername(e.target.value)} /></label>
      {mode === "forgot" && !reset ? <label className="job-field">{t("已验证邮箱", "Verified email")}<input required type="email" value={email} onChange={e => setEmail(e.target.value)} /></label> :
        <label className="job-field">{t("邮件验证码", "Code from email")}<input required autoComplete="one-time-code" value={code} onChange={e => setCode(e.target.value)} /></label>}
      {reset && <label className="job-field">{t("新密码", "New password")}<input type="password" autoComplete="new-password" required minLength={12} maxLength={1024} value={password} onChange={e => setPassword(e.target.value)} /></label>}
      <button type="submit" className="primary-button" disabled={busy}>{mode === "verify" ? t("验证", "Verify") : reset ? t("保存新密码", "Set new password") : t("获取重置码", "Request reset code")}</button>
      {mode === "forgot" && !reset && <button className="text-button" type="button" onClick={() => setReset(true)}>{t("已有重置码", "I have a reset code")}</button>}
    </>}
    {notice && <p role="status" className="form-notice">{notice}</p>}
    {error && <p role="alert" className="form-error">{error}</p>}
  </form>;
}

export function AccountEmail({ token, username }: { token: string; username: string }) {
  const { t } = usePreferences();
  const [profile, setProfile] = useState<{ email: string; verified: boolean }>();
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  async function load() {
    try { const p = await getAccountEmail(token); setProfile(p); setEmail(p.email); }
    catch { setError(t("无法读取账户邮箱。", "Unable to load the account email.")); }
  }
  useEffect(() => { void load(); }, [token]);
  async function save(e: FormEvent) {
    e.preventDefault(); setBusy(true); setError(""); setNotice("");
    try {
      await saveAccountEmail(email, password, token); setPassword(""); await load();
      setNotice(t("邮箱设置已保存。", "Email settings saved."));
    } catch { setError(t("保存失败，请检查邮箱和当前密码。", "Unable to save. Check the email and current password.")); }
    finally { setBusy(false); }
  }
  return <div className="panel branding-form"><h2>{t("我的邮箱", "My email")}</h2><form className="branding-form" onSubmit={save}>
      <label className="job-field">{t("邮箱", "Email")}<input type="email" value={email} maxLength={254} onChange={e => setEmail(e.target.value)} /></label>
      {profile?.email && <p>{profile.verified ? t("已验证", "Verified") : t("待验证", "Awaiting verification")}</p>}
      <label className="job-field">{t("当前密码", "Current password")}<input type="password" autoComplete="current-password" required value={password} onChange={e => setPassword(e.target.value)} /></label>
      <button className="primary-button" disabled={busy || !profile}>{profile?.email && !profile.verified && email === profile.email ? t("重新发送验证码", "Resend verification code") : t("保存邮箱", "Save email")}</button>
      {error && <p className="form-error" role="alert">{error}</p>}{notice && <p className="form-notice" role="status">{notice}</p>}
    </form>{profile?.email && !profile.verified && <EmailChallengeForm key={profile.email} mode="verify" preset={username} onComplete={() => void load()} />}</div>;
}
