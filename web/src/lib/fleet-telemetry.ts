import { getFleetSamples, getNodeInventory, getNodeObservations, type FleetSample } from "../api/client";
import type { NodeInventorySnapshot } from "../api/contracts";

// Each worker owns one request at a time. Preserve input order and stop taking
// new work on cancellation, including when the current request rejects.
export async function mapConcurrent<T, U>(items: readonly T[], limit: number, read: (item: T) => Promise<U>, signal?: AbortSignal) {
  const result = new Array<U>(items.length);
  let next = 0;
  let failed = false;
  async function worker() {
    try {
      while (!failed && next < items.length) {
        signal?.throwIfAborted();
        const index = next++;
        result[index] = await read(items[index]);
      }
    } catch (error) {
      failed = true;
      throw error;
    }
  }
  await Promise.all(Array.from({length: Math.min(limit, items.length)}, worker));
  return result;
}

export function fleetTelemetryReader(token: string) {
  const hardware = new Map<string, NodeInventorySnapshot | undefined>();
  let expiresAt = 0;
  return async (ids: string[], signal?: AbortSignal) => {
    if (Date.now() >= expiresAt) {
      hardware.clear();
      expiresAt = Date.now() + 60_000;
    }
    const result = new Map<string, FleetSample>();
    if (ids.length < 8) {
      await mapConcurrent(ids, 4, async id => {
        const [observations, inventory] = await Promise.all([
          getNodeObservations(id, token, 2, signal).catch(() => []),
          hardware.has(id) ? hardware.get(id) : getNodeInventory(id, token, signal).catch(() => undefined),
        ]);
        signal?.throwIfAborted();
        if (inventory) hardware.set(id, inventory);
        result.set(id, {observations, inventory});
      }, signal);
      return result;
    }
    const batches: {ids: string[], inventory: boolean}[] = [];
    for (let offset = 0; offset < ids.length; offset += 32) {
      const batch = ids.slice(offset, offset + 32);
      batches.push({ids: batch, inventory: batch.some(id => !hardware.has(id))});
    }
    await mapConcurrent(batches, 4, async batch => {
      const records = await getFleetSamples(batch.ids, batch.inventory, token, signal);
      signal?.throwIfAborted();
      for (const id of batch.ids) {
        const sample = records[id];
        if (!sample || !Array.isArray(sample.observations)) throw new Error("Incomplete telemetry response");
        if (batch.inventory) {
          hardware.set(id, sample.inventory);
        }
        result.set(id, {observations: sample.observations, inventory: hardware.get(id)});
      }
    }, signal);
    return result;
  };
}
