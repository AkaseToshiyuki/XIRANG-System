import type { SharedSpace } from "../api/contracts";

const names = new Intl.Collator("zh-CN", { numeric: true });

export function compareNames(a: string, b: string) {
  return names.compare(a, b) || (a < b ? -1 : a > b ? 1 : 0);
}

function volumeRank(space: SharedSpace) {
  if (space.primary || space.id === "share_default") return 0;
  return space.purpose === "build" ? 1 : 2;
}

export function compareSharedSpaces(a: SharedSpace, b: SharedSpace) {
  return volumeRank(a) - volumeRank(b) || compareNames(a.name, b.name) || compareNames(a.id, b.id);
}
