import { Fragment, useId, useLayoutEffect, useRef } from "react";
import type { MailSettings, MailTemplate, UserGroup } from "../api/contracts";
import { mailRequestId } from "../lib/mail";
import { usePreferences } from "../app/preferences";

function TemplateField({ label, value, fields, onChange, multiline = false }: {
  label: string; value: string; fields: string[]; onChange: (value: string) => void; multiline?: boolean;
}) {
  const id = useId();
  const mirror = useRef<HTMLDivElement>(null);
  const container = useRef<HTMLDivElement>(null);

  function alignHighlight() {
    const control = container.current?.querySelector("input, textarea");
    const layer = mirror.current;
    if (!(control instanceof HTMLElement) || !layer) return;
    layer.style.width = control.clientWidth + "px";
    layer.style.height = control.clientHeight + "px";
    layer.scrollTop = control.scrollTop;
    layer.scrollLeft = control.scrollLeft;
  }
  useLayoutEffect(() => {
    const control = container.current?.querySelector("input, textarea");
    if (!control) return;
    const observer = new ResizeObserver(alignHighlight);
    observer.observe(control);
    return () => observer.disconnect();
  }, []);
  useLayoutEffect(alignHighlight, [value]);
  const input = {
    id, required: true, value, spellCheck: false,
    onChange: (e: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>) => onChange(e.target.value),
    onScroll: alignHighlight, onSelect: alignHighlight,
  };
  return <div className="job-field"><label htmlFor={id}>{label}</label>
    <div ref={container} className={multiline ? "mail-template-field multiline" : "mail-template-field"}>
      <div aria-hidden="true" className="mail-template-mirror" ref={mirror}>{value.split(/(\{[A-Za-z][A-Za-z0-9_]*\})/g).map((part, i) =>
        part.startsWith("{") && fields.includes(part.slice(1, -1)) ? <mark key={i}>{part}</mark> : <Fragment key={i}>{part}</Fragment>)}{"\u200b"}</div>
      {multiline ? <textarea {...input} rows={4} maxLength={8000} /> : <input {...input} maxLength={160} />}
    </div>
  </div>;
}

export function MailRuleEditor({ draft, onChange, id, select, groups }: {
  draft: MailSettings; onChange: (d: MailSettings) => void; id: string; select: (id: string) => void; groups: UserGroup[];
}) {
  const { t } = usePreferences();
  const labels: Record<string, string> = {
    hardware: t("硬件故障", "Hardware errors"), temperature: t("持续高温", "Sustained high temperature"),
    nodeOffline: t("节点离线", "Node offline"), clusterDigest: t("每日集群简报", "Daily cluster digest"),
    storageLow: t("存储空间不足", "Low storage"), scheduling: t("调度异常", "Scheduling anomalies"),
    monthlyBill: t("月度账单", "Monthly usage statement"), activation: t("新用户欢迎", "Account welcome"),
    announcement: t("管理员公告", "Administrator announcements"),
  };
  const triggers: Record<string, string> = {
    hardware: t("节点新增一条错误级硬件事件时发送。", "Send when a node records a new hardware error."),
    temperature: t("同一个 CPU 或 GPU 传感器连续超过阈值时发送一次，降温后可再次触发。", "Send once when the same CPU or GPU sensor stays above the threshold. Cooling rearms the rule."),
    nodeOffline: t("节点处于失联或离线状态，且最后一次心跳超过设定时长时发送。", "Send after an unreachable or offline node has missed heartbeats for the specified duration."),
    clusterDigest: t("每天汇总就绪节点数和节点总数，按 UTC 日发送一次。", "Send ready and total node counts once per UTC day."),
    storageLow: t("共享卷剩余容量达到阈值，或集群存储告警触发时发送。同一来源每天最多一次。", "Send when free space reaches the threshold or a storage alert fires, once per source per UTC day."),
    scheduling: t("作业启动前失败或失去执行节点时发送。", "Send when a job fails before starting or becomes orphaned."),
    monthlyBill: t("每月汇总上个 UTC 自然月的费用，发送给有用量的账户本人。", "Send the previous UTC month’s charges to each account with recorded usage."),
    activation: t("账户已开通且邮箱完成验证后，向本人发送欢迎邮件。", "Welcome the account owner once the account is active and the email address is verified."),
    announcement: t("管理员提交公告时，向已验证邮箱的有效账户发送。", "Send to active, verified accounts when an administrator publishes an announcement."),
  };
  const rule = draft.templates[id];
  if (!rule) return null;
  const kind = rule.trigger || id;
  const preset = draft.presets?.[kind] || draft.templates[kind];
  const fields = ["title", "name", ...(draft.fields?.[kind] || [])];
  const groupIds = rule.groupIds || [];
  const custom = !labels[id];
  const update = (patch: Partial<MailTemplate>) => onChange({ ...draft, templates: { ...draft.templates, [id]: { ...rule, ...patch } } });
  function create() {
    const key = "rule_" + mailRequestId();
    onChange({ ...draft, templates: { ...draft.templates, [key]: { ...preset, trigger: kind, name: labels[kind], enabled: false, groupIds: [] } } });
    select(key);
  }
  function remove() {
    const templates = { ...draft.templates };
    delete templates[id]; onChange({ ...draft, templates }); select(kind);
  }
  const audience = kind === "monthlyBill" || kind === "activation" ? t("默认发给账户本人；选组后仅限这些组的账户本人。", "Account owners receive their own mail. Select groups to limit eligible owners.")
    : kind === "announcement" ? t("未选组时发给所有有效且已验证邮箱的账户。", "With no group selected, all active verified accounts receive announcements.")
    : t("未选组时发给管理员收件邮箱。选组后发给组内有效且已验证邮箱的成员。", "The administrator mailbox is the default. Selected groups receive mail through their active verified members.");
  return <fieldset className="mail-rule-editor"><legend>{t("通知规则", "Notification rules")}</legend>
    <div className="mail-rule-picker"><label className="job-field">{t("通知类别", "Notification category")}<select value={id} onChange={e => select(e.target.value)}>
      {Object.entries(draft.templates).map(([key,v]) => <option key={key} value={key}>{v.name || labels[key] || key}</option>)}</select></label>
      <button type="button" className="text-button" onClick={create} disabled={Object.keys(draft.templates).length >= 64}>{t("新建规则", "New rule")}</button>
      {custom && <button type="button" className="danger-button" onClick={remove}>{t("删除规则", "Delete rule")}</button>}</div>
    {custom && <><label className="job-field">{t("规则名称", "Rule name")}<input required value={rule.name || ""} maxLength={80} onChange={e => update({ name: e.target.value })}/></label>
      <label className="job-field">{t("触发事件", "Trigger event")}<select value={kind} onChange={e => {
        const next=e.target.value;
        const nextRule={ ...(draft.presets?.[next] || draft.templates[next]), trigger:next, name:rule.name, enabled:rule.enabled, groupIds };
        onChange({ ...draft,templates:{ ...draft.templates,[id]:nextRule } });
      }}>{Object.keys(labels).filter(key => draft.templates[key]).map(key=><option key={key} value={key}>{labels[key]}</option>)}</select></label></>}
    <label className="policy-choice"><input type="checkbox" checked={rule.enabled} onChange={e => update({enabled:e.target.checked})}/> {t("启用此类别", "Enable this category")}</label>
    <p>{triggers[kind]}</p>
    {["temperature", "nodeOffline", "storageLow"].includes(kind) && <div className="mail-thresholds">
      {kind==="temperature" && <label className="job-field">{t("温度高于（°C）","Temperature above (°C)")}<input type="number" required min={1} max={200} value={rule.temperatureC ?? ""} onChange={e=>update({temperatureC:Number(e.target.value)})}/></label>}
      {(kind==="temperature" || kind==="nodeOffline") && <label className="job-field">{t("持续时长（分钟）","Duration (minutes)")}<input type="number" required min={1} max={1440} value={rule.durationMinutes ?? ""} onChange={e=>update({durationMinutes:Number(e.target.value)})}/></label>}
      {kind==="storageLow" && <label className="job-field">{t("剩余空间阈值（%）","Free space threshold (%)")}<input type="number" required min={1} max={99} value={rule.freePercent ?? draft.storageFreePercent} onChange={e=>update({freePercent:Number(e.target.value)})}/></label>}
    </div>}
    <fieldset className="mail-audiences"><legend>{t("收件用户组","Recipient groups")}</legend>
      {groups.map(g=><label key={g.id}><input type="checkbox" disabled={g.disabled && !groupIds.includes(g.id)} checked={groupIds.includes(g.id)} onChange={e=>update({groupIds:e.target.checked?[...groupIds,g.id]:groupIds.filter(x=>x!==g.id)})}/>{g.name}</label>)}
      {groupIds.filter(id => !groups.some(g => g.id === id)).map(id => <label key={id}>
        <input type="checkbox" checked onChange={() => update({ groupIds: groupIds.filter(group => group !== id) })} />
        {t(`已删除用户组（${id}）`, `Removed group (${id})`)}</label>)}
      <small>{audience}</small></fieldset>
    <TemplateField label={t("主题模板","Subject template")} value={rule.subject} fields={fields} onChange={subject=>update({subject})}/>
    <TemplateField label={t("正文模板","Message template")} value={rule.body} fields={[...fields,"message"]} multiline onChange={body=>update({body})}/>
    <small>{t("可用变量","Available fields")} · {[...fields,"message"].map(f=>"{"+f+"}").join("  ")}</small>
    {preset && <button type="button" className="text-button" onClick={()=>update({subject:preset.subject,body:preset.body})}>{t("恢复默认模板","Restore default template")}</button>}
  </fieldset>;
}
