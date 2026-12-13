import { useEffect, useId, useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent } from "react";
import { createPortal } from "react-dom";
import type { DailyUsageCost, UsageCost } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { formatAmount, formatCharges, gpuDeviceHours, memoryGiBHours, usageNumber } from "../lib/accounting-units";

export type ActivityDay = DailyUsageCost & { recorded: boolean };

export function UsageHeatmap({ daily, currency }: { daily: ActivityDay[]; currency: string }) {
  const { t } = usePreferences();
  const grid = useRef<HTMLDivElement>(null);
  const id = useId();
  const [cell, setCell] = useState<HTMLButtonElement | null>(null);
  const [tabDate, setTabDate] = useState("");
  const active = cell && daily.find(day => day.date === cell.value);
  const tabStop = daily.some(day => day.date === tabDate) ? tabDate : daily[0]?.date;
  const intensity = daily.map(day => (currency && day.cost.totalCostMicros) || day.wallTimeMillis);
  const maximum = Math.max(1, ...intensity);

  useEffect(() => {
    if (!cell) return;
    function outside(event: PointerEvent) {
      const target = event.target as Node;
      if (!grid.current?.contains(target) && !document.getElementById(id)?.contains(target)) setCell(null);
    }
    function escape(event: globalThis.KeyboardEvent) {
      if (event.key === "Escape") setCell(null);
    }
    document.addEventListener("pointerdown", outside);
    document.addEventListener("keydown", escape);
    return () => {
      document.removeEventListener("pointerdown", outside);
      document.removeEventListener("keydown", escape);
    };
  }, [cell, id]);

  function navigate(event: KeyboardEvent<HTMLButtonElement>, index: number) {
    let next: number;
    switch (event.key) {
      case "ArrowLeft": next = index - 1; break;
      case "ArrowRight": next = index + 1; break;
      case "ArrowUp": next = index - 7; break;
      case "ArrowDown": next = index + 7; break;
      case "Home": next = 0; break;
      case "End": next = daily.length - 1; break;
      default: return;
    }
    event.preventDefault();
    grid.current?.querySelectorAll("button")[Math.max(0, Math.min(next, daily.length - 1))]?.focus();
  }

  return <div className="usage-heatmap" role="group" aria-label={t("每日资源活动", "Daily resource activity")} ref={grid}
    onPointerLeave={event => {
      if (event.pointerType !== "touch") setCell(grid.current?.querySelector<HTMLButtonElement>("button:focus-visible") ?? null);
    }}>
    {daily.map((day, index) => <button key={day.date} type="button" value={day.date} aria-label={day.date}
      aria-describedby={active?.date === day.date ? id : undefined} tabIndex={day.date === tabStop ? 0 : -1}
      style={{ "--heat": .08 + .92 * intensity[index] / maximum } as CSSProperties}
      onPointerEnter={event => { if (event.pointerType !== "touch") setCell(event.currentTarget); }}
      onFocus={event => { setTabDate(day.date); setCell(event.currentTarget); }}
      onBlur={() => setCell(null)} onKeyDown={event => navigate(event, index)}
      onClick={event => setCell(event.currentTarget)}><i aria-hidden="true" /></button>)}
    {active && cell && <DayDetails id={id} day={active} cell={cell} currency={currency} />}
  </div>;
}

function DayDetails({ id, day, cell, currency }: { id: string; day: ActivityDay; cell: HTMLButtonElement; currency: string }) {
  const { t } = usePreferences();
  const tip = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const element = tip.current;
    const grid = cell.parentElement;
    if (!element || !grid) return;
    const position = () => {
      const rect = cell.getBoundingClientRect();
      const bounds = grid.getBoundingClientRect();
      const viewport = document.documentElement;
      const width = element.offsetWidth, height = element.offsetHeight, margin = 8;
      let left = rect.left + (rect.width - width) / 2;
      let top = rect.top + (rect.height - height) / 2;
      if (bounds.left >= width + margin) left = bounds.left - width;
      else if (bounds.right + width + margin <= viewport.clientWidth) left = bounds.right;
      else if (bounds.top >= height + margin) top = bounds.top - height;
      else if (bounds.bottom + height + margin <= viewport.clientHeight) top = bounds.bottom;
      else top = rect.top >= height + margin ? rect.top - height : rect.bottom;
      element.style.left = Math.max(margin, Math.min(left, viewport.clientWidth - width - margin)) + "px";
      element.style.top = Math.max(margin, Math.min(top, viewport.clientHeight - height - margin)) + "px";
      element.style.visibility = rect.bottom <= 0 || rect.top >= viewport.clientHeight ? "hidden" : "visible";
    };
    position();
    const observer = new ResizeObserver(position);
    observer.observe(element);
    observer.observe(cell);
    window.addEventListener("scroll", position, true);
    window.addEventListener("resize", position);
    return () => { observer.disconnect(); window.removeEventListener("scroll", position, true); window.removeEventListener("resize", position); };
  }, [cell]);

  const usage = day.interactiveUsage;
  const storage = (day.workspaceByteSeconds + (usage?.workspaceByteSeconds?.nanofraction ?? 0) / 1e9) / (2 ** 30 * 86400);
  const amount = (select: (c: UsageCost) => number) => day.currency === "" ? formatCharges(day, select, currency) : formatAmount(select(day.cost));
  const rows = [
    ["CPU", usageNumber(day.cpuUsageMicros / 3_600_000_000) + t(" 核心时", " core·h"), amount(c => c.cpuCostMicros)],
    [t("内存", "Memory"), usageNumber(memoryGiBHours(day.memoryByteSeconds, usage?.memoryByteSeconds.nanofraction)) + " GiB·h", amount(c => c.memoryCostMicros)],
    ["GPU", usageNumber(gpuDeviceHours(day.gpuDeviceSeconds, usage?.gpuDeviceSeconds.nanofraction)) + t(" 卡时", " device·h"), amount(c => c.gpuCostMicros)],
    [t("工作区", "Workspace"), usageNumber(storage) + t(" GiB·日", " GiB·d"), amount(c => c.storageCostMicros - (c.sharedStorageCostMicros ?? 0))],
    ...((day.sharedStorageMeteredSeconds ?? 0) > 0 ? [[t("个人共享存储", "Personal shared storage"), usageNumber(day.sharedStorageGiBDays ?? 0) + t(" GiB·日", " GiB·d"), amount(c => c.sharedStorageCostMicros ?? 0)] as const] : []),
  ] as const;
  return createPortal(<div ref={tip} role="tooltip" id={id} className="usage-day-detail">
    <time dateTime={day.date}>{day.date}</time>
    {day.recorded ? <>
      <table><thead><tr><th>{t("资源", "Resource")}</th><th>{t("计费用量", "Metered usage")}</th><th>{t("费用", "Cost")}</th></tr></thead>
        <tbody>{rows.map(([resource, quantity, cost]) => <tr key={resource}><th scope="row">{resource}</th><td>{quantity}</td><td>{cost}</td></tr>)}</tbody>
      </table>
      <div className="usage-day-total"><span>{t("当日合计", "Daily total")}</span><strong>{formatCharges(day, undefined, currency)}</strong></div>
    </> : <p>{t("当日无用量记录", "No usage recorded for this day")}</p>}
  </div>, document.body);
}
