import { useEffect, useState, type FormEvent } from "react";
import { announceByMail, getMailSettings, getMailStatus, saveMailSettings, getUserGroups } from "../api/client";
import type { MailSettings, UserGroup } from "../api/contracts";
import { usePreferences } from "../app/preferences";

import { mailRequestId } from "../lib/mail";
import { MailRuleEditor } from "./MailRuleEditor";

const deliveryFailures: Record<string, { zh: string; en: string }> = {
  configuration: { zh: "检查 SMTP 设置", en: "Check the SMTP settings" },
  dns: { zh: "无法解析 SMTP 服务器名称", en: "SMTP host lookup failed" },
  connect: { zh: "无法连接 SMTP 服务器", en: "Could not connect to the SMTP server" },
  greeting: { zh: "未收到有效的 SMTP 欢迎消息，请检查端口和加密方式", en: "No valid SMTP greeting. Check the port and encryption mode" },
  certificate: { zh: "无法验证 SMTP 服务器证书", en: "SMTP certificate verification failed" },
  starttls: { zh: "服务器未通告 STARTTLS，请检查端口和加密方式", en: "STARTTLS was not advertised. Check the port and encryption mode" },
  tls: { zh: "TLS 协商失败，请检查加密方式", en: "TLS negotiation failed. Check the encryption mode" },
  auth: { zh: "SMTP 认证失败，请检查用户名、密码和认证方式", en: "SMTP authentication failed. Check the credentials and authentication method" },
  sender: { zh: "发件人校验失败，请检查发件地址和中继权限", en: "Sender validation failed. Check the sender address and relay permissions" },
  recipient: { zh: "收件人校验失败，请检查收件地址和中继权限", en: "Recipient validation failed. Check the recipient address and relay permissions" },
  data: { zh: "邮件未获中继确认", en: "Message acceptance was not confirmed" },
};

export function MailSettingsForm({ token }: { token: string }) {
  const { t } = usePreferences();
  const [groups,setGroups]=useState<UserGroup[]>([]);
  const [status, setStatus] = useState<Awaited<ReturnType<typeof getMailStatus>>>();
  const [draft, setDraft] = useState<MailSettings>();
  const [secret, setSecret] = useState("");
  const [kind, setKind] = useState("hardware");
  const [title, setTitle] = useState("");
  const [message, setMessage] = useState("");
  const [announcementId, setAnnouncementId] = useState("");
  const [savedAnnouncement, setSavedAnnouncement] = useState(false);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  async function load() {
    const [c, items] = await Promise.all([getMailSettings(token), getUserGroups(token)]);
    if (!c?.templates?.hardware || !Object.values(c.templates).every(rule =>
      rule && typeof rule.subject === "string" && typeof rule.body === "string")) {
      throw new Error("Invalid mail settings");
    }
    setGroups(items); setDraft(c); setError("");
    setKind(id => c.templates[id] ? id : "hardware");
    setSavedAnnouncement(c.enabled && Object.entries(c.templates).some(([id,rule])=>rule.enabled && (rule.trigger||id)==="announcement"));
    setStatus(await getMailStatus(token));
  }
  useEffect(() => { void load().catch(() => setError(t("无法读取邮件设置。", "Unable to load email settings."))); }, [token]);
  async function save(e: FormEvent) {
    e.preventDefault(); if (!draft) return; setBusy(true); setError(""); setNotice("");
    try { await saveMailSettings(draft, secret || undefined, token); setSecret(""); await load(); setNotice(t("邮件设置已保存。", "Email settings saved.")); }
    catch { setError(t("保存失败，请检查 SMTP 参数、收件地址和模板；并发修改后请重新载入。", "Check the SMTP settings, recipient and templates. Reload if another administrator changed the settings.")); }
    finally { setBusy(false); }
  }
  async function announce(e: FormEvent) {
    e.preventDefault(); setBusy(true); setError(""); setNotice("");
    const id = announcementId || mailRequestId(); setAnnouncementId(id);
    try { await announceByMail(id, title, message, token); setTitle(""); setMessage(""); setAnnouncementId(""); setNotice(t("公告已加入发送队列。", "Announcement queued.")); }
    catch { setError(t("公告发送请求失败。", "Unable to queue the announcement.")); }
    finally { setBusy(false); }
  }
  const template = draft?.templates[kind];
  const failure = status?.lastFailureDetail && deliveryFailures[status.lastFailureDetail.stage];
  return <div className="panel branding-form mail-settings"><h2>{t("邮件通知", "Email notifications")}</h2>
    {status && <div className="mail-delivery-status">
      <p>{t("待发送", "Queued")} {status.queued} · {t("重试中", "Retrying")} {status.retrying}</p>
      {status.lastAccepted && <p>{t("SMTP 最近接收时间", "Last SMTP acceptance")} {new Date(status.lastAccepted).toLocaleString()}</p>}
      {status.lastFailure && <p>{t("最近失败", "Last failure")} {new Date(status.lastFailure).toLocaleString()}
        {status.lastFailureDetail && <> · {failure ? t(failure.zh, failure.en) : t("投递失败", "Delivery failed")}
          {status.lastFailureDetail.smtpCode && ` (SMTP ${status.lastFailureDetail.smtpCode})`}</>}
      </p>}
      <button type="button" className="text-button" onClick={() => void getMailStatus(token).then(setStatus).catch(() => setError(t("无法读取投递状态。", "Unable to read delivery status.")))}>{t("刷新投递状态", "Refresh delivery status")}</button>
    </div>}
    {draft && template && <form className="branding-form" onSubmit={save}>
      <label className="policy-choice"><input type="checkbox" checked={draft.enabled} onChange={e => setDraft({ ...draft, enabled: e.target.checked })} /> {t("启用邮件发送", "Enable email delivery")}</label>
      <div className="mail-endpoint">
        <label className="job-field">{t("SMTP 服务器", "SMTP host")}<input required={draft.enabled} value={draft.host} onChange={e => setDraft({ ...draft, host: e.target.value })} /></label>
        <label className="job-field">{t("端口", "Port")}<input type="number" min={1} max={65535} required value={draft.port} onChange={e => setDraft({ ...draft, port: Number(e.target.value) })} /></label>
        <label className="job-field">{t("加密方式", "Encryption")}<select value={draft.tlsMode} onChange={e => setDraft({ ...draft, tlsMode: e.target.value as MailSettings["tlsMode"] })}><option value="starttls">STARTTLS</option><option value="tls">{t("隐式 TLS", "Implicit TLS")}</option></select></label>
      </div>
      {draft.port === 587 && draft.tlsMode === "tls" && <p className="hint">{t("587 端口通常使用 STARTTLS，请核对中继设置。", "Port 587 usually uses STARTTLS. Check your relay settings.")}</p>}
      {draft.port === 465 && draft.tlsMode === "starttls" && <p className="hint">{t("465 端口通常使用隐式 TLS，请核对中继设置。", "Port 465 usually uses implicit TLS. Check your relay settings.")}</p>}
      <div className="mail-account-fields">
        <label className="job-field">{t("SMTP 用户名", "SMTP username")}<input value={draft.username} onChange={e => setDraft({ ...draft, username: e.target.value })} /></label>
        <label className="job-field">{t("SMTP 密码", "SMTP password")}<input type="password" autoComplete="new-password" value={secret} placeholder={draft.hasPassword ? t("已配置", "Configured") : ""} onChange={e => setSecret(e.target.value)} /></label>
        <label className="job-field">{t("发件邮箱", "Sender email")}<input type="email" required={draft.enabled} value={draft.from} onChange={e => setDraft({ ...draft, from: e.target.value })} /></label>
        <label className="job-field">{t("管理员收件邮箱", "Administrator recipient")}<input type="email" value={draft.adminEmail} onChange={e => setDraft({ ...draft, adminEmail: e.target.value })} /></label>
      </div>
      <MailRuleEditor draft={draft} onChange={setDraft} groups={groups} id={kind} select={setKind} />
      <div className="branding-actions"><button className="primary-button" disabled={busy}>{t("保存邮件设置", "Save email settings")}</button>
        <button type="button" className="text-button" disabled={busy} onClick={() => { setSecret(""); setNotice(""); void load().catch(() => setError(t("无法读取邮件设置。", "Unable to load email settings."))); }}>{t("重新载入邮件设置", "Reload email settings")}</button></div>
    </form>}
    {savedAnnouncement && <form className="branding-form" onSubmit={announce}>
      <h3>{t("向已验证邮箱发布公告", "Announce to verified accounts")}</h3>
      <label className="job-field">{t("公告标题", "Announcement title")}<input value={title} required maxLength={200} onChange={e => { setTitle(e.target.value); setAnnouncementId(""); }} /></label>
      <label className="job-field">{t("公告正文", "Announcement message")}<textarea value={message} required maxLength={8000} rows={4} onChange={e => { setMessage(e.target.value); setAnnouncementId(""); }} /></label>
      <button className="primary-button" disabled={busy}>{t("发送公告", "Send announcement")}</button>
    </form>}
    {notice && <p className="form-notice" role="status">{notice}</p>}{error && <p className="form-error" role="alert">{error}</p>}
  </div>;
}
