import type { CurrencyCosts, UsageCost } from "../api/contracts";

export const secondsPerHour = 3600;

export function memoryGiBHours(byteSeconds: number, nanofraction = 0): number {
  return (byteSeconds + nanofraction / 1e9) / (2 ** 30 * secondsPerHour);
}

export function gpuDeviceHours(deviceSeconds: number, nanofraction = 0): number {
  return (deviceSeconds + nanofraction / 1e9) / secondsPerHour;
}

export function usageNumber(value: number): string {
  if (value > 0 && value < 0.001) return "<0.001";
  return value.toLocaleString(undefined, { maximumFractionDigits: value < 1 ? 3 : 2 });
}

export function cpuTime(seconds: number, t: (zh: string, en: string) => string): string {
  if (seconds >= secondsPerHour) return `${usageNumber(seconds / secondsPerHour)} ${t("核时", "core·h")}`;
  if (seconds >= 60) return `${usageNumber(seconds / 60)} ${t("核分", "core·min")}`;
  return `${usageNumber(seconds)} ${t("核秒", "core·s")}`;
}

export function formatAmount(micros: number): string {
  return (micros / 1_000_000).toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 6 });
}

export function formatMoney(micros: number, currency: string): string {
  return `${currency || "CNY"} ${formatAmount(micros)}`;
}

export function costEntries(cost: UsageCost, currency: string, amounts?: CurrencyCosts): [string, UsageCost][] {
  return amounts && Object.keys(amounts).length
    ? Object.entries(amounts).sort(([a], [b]) => a.localeCompare(b))
    : [[currency, cost]];
}

export function formatCharges(row: { cost: UsageCost; costsByCurrency?: CurrencyCosts; currency?: string }, select = (c: UsageCost) => c.totalCostMicros, fallback = "CNY"): string {
  return costEntries(row.cost, row.currency || fallback, row.costsByCurrency)
    .map(([currency, cost]) => formatMoney(select(cost), currency)).join(" · ");
}
