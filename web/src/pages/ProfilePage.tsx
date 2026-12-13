import { useEffect, useState, type FormEvent } from "react";
import { getPersonalBill, saveMyDisplayName } from "../api/client";
import type { AccessPrincipal, PersonalBill, UsageCost } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { AccountEmail } from "../components/AccountEmail";
import { costEntries } from "../lib/accounting-units";
import "./ProfilePage.css";

export default function ProfilePage({ principal, token, onRename }: {principal: AccessPrincipal; token: string; onRename: (name: string) => void}) {
  const { t } = usePreferences();
  const editable = Boolean(principal.userId && principal.authMethod === "local_password");
  const [billing, setBilling] = useState(false);
  const current = principal.displayName || principal.subject;
  const [name, setName] = useState(current);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  async function save(event: FormEvent) {
    event.preventDefault();
    setBusy(true); setNotice(""); setError("");
    try {
      const saved = await saveMyDisplayName(name, token);
      onRename(saved.displayName); setName(saved.displayName);
      setNotice(t("备注名称已保存。", "Display name saved."));
    } catch { setError(t("无法保存备注名称。", "Unable to save display name.")); }
    finally { setBusy(false); }
  }
  return <section className="profile-page">
    <header className="page-header"><h1>{t("个人信息", "My profile")}</h1></header>
    <nav className="alert-tabs" aria-label={t("个人信息分类", "Profile sections")}>
      <button type="button" className={billing ? "" : "active"} aria-pressed={!billing} onClick={() => setBilling(false)}>{t("账户资料", "Account details")}</button>
      <button type="button" className={billing ? "active" : ""} aria-pressed={billing} onClick={() => setBilling(true)}>{t("分时账单", "Hourly bill")}</button>
    </nav>
    {billing ? <Bill token={token} /> : <div className="profile-grid">
      <form className="panel branding-form" onSubmit={save}>
        <h2>{t("账户资料", "Account details")}</h2>
        <label className="job-field">{t("用户名", "Username")}<input value={principal.subject} readOnly /></label>
        <label className="job-field">{t("备注名称", "Display name")}<input value={name} maxLength={128} readOnly={!editable} disabled={busy} onChange={e => {setName(e.target.value); setNotice(""); setError("");}} /></label>
        {editable && <button className="primary-button" disabled={busy || name === current || new TextEncoder().encode(name.trim()).length > 128}>{t("保存名称", "Save name")}</button>}
        {notice && <p role="status" className="form-notice">{notice}</p>}
        {error && <p role="alert" className="form-error">{error}</p>}
      </form>
      {editable && <AccountEmail token={token} username={principal.subject} />}
    </div>}
  </section>;
}

function Bill({ token }: {token: string}) {
  const { t, language } = usePreferences();
  const [date, setDate] = useState(() => new Date().toISOString().slice(0, 10));
  const [bill, setBill] = useState<PersonalBill>();
  const [error, setError] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    setBill(undefined); setError(false);
    if (date) void getPersonalBill(date, token, controller.signal).then(value => {
      if (!controller.signal.aborted) setBill(value);
    }).catch(() => { if (!controller.signal.aborted) setError(true); });
    return () => controller.abort();
  }, [date, token]);
  const visible = bill?.date === date ? bill : undefined;
  const format = new Intl.NumberFormat(language, { maximumFractionDigits: 6 });
  const amounts = (c: UsageCost) => [c.cpuCostMicros,c.memoryCostMicros,c.gpuCostMicros,c.storageCostMicros-(c.sharedStorageCostMicros ?? 0),c.sharedStorageCostMicros ?? 0,c.totalCostMicros].map((v,i) => <td key={i}>{format.format(v / 1_000_000)}</td>);
  return <section className="panel profile-bill"><div className="profile-bill-heading">
    <h2>{t("分时账单", "Hourly bill")}</h2><label className="job-field">{t("账单日期（UTC）", "Billing date (UTC)")}<input type="date" required value={date} onChange={e => setDate(e.target.value)} /></label>
  </div>
    {error && <p role="alert" className="form-error">{t("无法读取账单。", "Unable to load bill.")}</p>}
    {date && !error && !visible && <p role="status">{t("正在加载…", "Loading…")}</p>}
    {visible && <>
      <div className="profile-table"><table><caption>{t("费用明细", "Charge details")}{visible.currency && " · " + visible.currency}</caption>
        <thead><tr>{[t("时段（UTC）","Hour (UTC)"),"CPU",t("内存","Memory"),"GPU",t("工作区","Workspace"),t("个人共享存储","Personal shared storage"),t("合计","Total")].map(label => <th key={label} scope="col">{label}</th>)}</tr></thead>
        <tbody>{visible.hours.flatMap(row => costEntries(row.cost, row.currency || visible.currency, row.costsByCurrency).map(([currency, cost]) => <tr key={row.hour + currency}><th scope="row">{row.hour}{!visible.currency && " · " + currency}</th>{amounts(cost)}</tr>))}
          {visible.dailyOnly && <tr><th scope="row">{t("历史日汇总", "Daily-only history")}{!visible.currency && " · " + visible.dailyOnlyCurrency}</th>{amounts(visible.dailyOnly)}</tr>}
          {!visible.hours.length && !visible.dailyOnly && <tr><td colSpan={7}>{t("当日暂无用量记录。", "No usage recorded for this day.")}</td></tr>}
        </tbody><tfoot>{costEntries(visible.total, visible.currency, visible.costsByCurrency).map(([currency, cost]) => <tr key={currency}><th scope="row">{t("当日合计", "Daily total")}{!visible.currency && " · " + currency}</th>{amounts(cost)}</tr>)}</tfoot>
      </table></div>
      {visible.timeSplitEstimated && <small>{t("跨时段采样按时间分摊。", "Samples spanning periods are prorated.")}</small>}
      {visible.accountingGap && <p className="form-notice">{t("部分时段缺少用量记录。", "Usage records are incomplete for part of this day.")}</p>}
    </>}
  </section>;
}
