import { cpuTemperature } from "../lib/cpu-temperature";
import { useState, type CSSProperties } from "react";
import type { NodeResourceObservation } from "../api/contracts";
import { usePreferences } from "../app/preferences";
import { nodeDisplayName } from "../lib/node-name";
import { telemetryState, type NodeSample } from "../lib/telemetry-state";
import { percentage } from "../lib/format";

type Scale = "load" | "temperature";

function peakGPU(sample: NodeResourceObservation, scale: Scale) {
  const values = (sample.accelerators ?? []).flatMap(device => {
    const available = scale === "load" ? device.utilizationAvailable : device.temperatureAvailable;
    const value = scale === "load" ? device.utilizationPercent : device.temperatureC;
    return available ? [value ?? 0] : [];
  });
  if (values.length) return Math.max(...values);
  if (scale === "load" && sample.gpuUtilizationAvailable) return sample.gpuUtilizationPercent ?? 0;
  if (scale === "temperature" && sample.gpuTemperatureAvailable) return sample.gpuTemperatureC ?? 0;
  return undefined;
}

function intensity(value: number, scale: Scale) {
  const fraction = scale === "load" ? value / 100 : (value - 30) / 60;
  return Math.round(Math.min(1, Math.max(0, fraction)) * 4);
}
function tint(level: number): CSSProperties {
  return { "--heat-step": level } as CSSProperties;
}

export function NodeHeatmaps({ samples, loading, failed, now }: { samples: NodeSample[]; loading: boolean; failed: boolean; now: number }) {
  const { t } = usePreferences();
  const [query, setQuery] = useState("");
  const [page, setPage] = useState(0);
  const pageSize = 32;
  const normalized = query.trim().toLowerCase();
  const matches = normalized ? samples.filter(({ node }) =>
    [nodeDisplayName(node), node.name, node.id].some(name => name?.toLowerCase().includes(normalized))) : samples;
  const pageCount = Math.max(1, Math.ceil(matches.length / pageSize));
  const current = Math.min(page, pageCount - 1);
  const rows = matches.slice(current * pageSize, (current + 1) * pageSize).map(sample => {
    const { node } = sample;
    const state = telemetryState(sample, now, failed, t);
    const observation = !state ? sample.observations[0] : undefined;
    const load = observation ? [
      node.capacity.milliCpu > 0 ? percentage(observation.usedMilliCpu, node.capacity.milliCpu) : undefined,
      node.capacity.memoryBytes > 0 ? percentage(observation.usedMemoryBytes, node.capacity.memoryBytes) : undefined,
      peakGPU(observation, "load"),
    ] : [];
    const cpu = cpuTemperature(observation);
    const temperature = observation ? [
      cpu.value,
      peakGPU(observation, "temperature"),
    ] : [];
    return { id: node.id, name: nodeDisplayName(node), state, load, temperature, control: cpu.control };
  });
  return <div className="node-heatmaps">
    {(samples.length > pageSize || query) && <div className="heatmap-controls">
      <label>{t("查找节点", "Find node")} <input type="search" value={query} onChange={event => { setQuery(event.target.value); setPage(0); }} /></label>
      <button type="button" disabled={!current} onClick={() => setPage(current - 1)}>{t("上一页", "Previous page")}</button>
      <span aria-live="polite">{current + 1} / {pageCount}</span>
      <button type="button" disabled={current + 1 >= pageCount} onClick={() => setPage(current + 1)}>{t("下一页", "Next page")}</button>
    </div>}
    {(["load", "temperature"] as const).map(scale => {
      const load = scale === "load";
      const title = load ? t("负载热力图", "Load heatmap") : t("温度热力图", "Temperature heatmap");
      const headers = load ? ["CPU", t("内存", "RAM"), t("GPU 峰值", "Peak GPU")] : ["CPU", t("GPU 最高", "Max GPU")];
      return <section key={scale} className={`panel node-heatmap node-heatmap--${scale}`} aria-label={title}>
        <header className="panel-heading"><h2>{title}</h2>
          <div className="heat-scale" aria-hidden="true"><span>{load ? "0%" : "30°C"}</span>
            {[0, 1, 2, 3, 4].map(level => <i key={level} style={tint(level)} />)}
            <span>{load ? "100%" : "90°C"}</span>
          </div>
        </header>
        {rows.length ? <table aria-label={title}><thead><tr>
          <th scope="col">{t("节点", "Node")}</th>{headers.map(label => <th scope="col" key={label}>{label}</th>)}
        </tr></thead><tbody>{rows.map(row => <tr key={row.id}>
          <th scope="row"><span title={row.name}>{row.name}</span>{row.state && <small>{row.state}</small>}</th>
          {headers.map((label, index) => {
            const value = row[scale][index];
            const valid = value !== undefined && Number.isFinite(value);
            return <td key={label}>{valid
              ? <span className="heat-reading" style={tint(intensity(value, scale))}>{Math.round(value)}{load ? "%" : index === 0 && row.control ? "° Tctl" : "°C"}</span>
              : <span className="heat-missing" aria-label={row.state || t("无数据", "No data")}>—</span>}</td>;
          })}
        </tr>)}</tbody></table> : <div className="compact-empty">{loading ? t("正在读取节点…", "Loading nodes…") : t("暂无节点数据", "No node data")}</div>}
      </section>;
    })}
  </div>;
}
