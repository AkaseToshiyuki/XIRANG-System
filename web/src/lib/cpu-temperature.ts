import type { NodeResourceObservation } from "../api/contracts";

// Older agents included the AMD cooling-control value in their CPU maximum.
export function cpuTemperature(observation?: NodeResourceObservation): { value?: number; control: boolean } {
  const channels = Object.entries(observation?.cpuSensorTemperatures ?? {});
  const isControl = (id: string) => /(?:^|\s)tctl$/i.test(id) || /k10temp\/.*\/temp1$/i.test(id);
  const controls = channels.filter(([id]) => isControl(id));
  if (controls.length) {
    const physical = channels.filter(([id]) => !isControl(id));
    if (physical.length) return { value: Math.max(...physical.map(([, value]) => value)), control: false };
    return { value: Math.max(...controls.map(([, value]) => value)), control: true };
  }
  return { value: (observation?.cpuTemperatureAvailable ?? (observation?.cpuTemperatureC ?? 0) > 0) ? observation?.cpuTemperatureC ?? 0 : undefined, control: false };
}
