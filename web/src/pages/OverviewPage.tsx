import { fleetTelemetryReader } from "../lib/fleet-telemetry";
import { useNodeIndicators } from "../lib/use-node-indicators";
import { nodeDisplayName } from "../lib/node-name";
import { useEffect, useMemo, useState } from "react";
import { getNodes, getTopology } from "../api/client";
import type { ClusterNode, TopologySnapshot } from "../api/contracts";
import { pollWhileVisible } from "../lib/telemetry-polling";
import { telemetryState, type NodeSample } from "../lib/telemetry-state";
import { NodeHeatmaps } from "../components/NodeHeatmaps";
import { MetricCard } from "../components/MetricCard";
import { formatBitRate, formatBytes, formatWholePercent, percentage, relativeTime } from "../lib/format";
import { usePreferences } from "../app/preferences";
import { aggregateInterfaceRates, buildObservedLinks, nodeRate, NodeTopologyGraph, type NodeRate } from "./TopologyPage";

interface OverviewPageProps {
  isAdmin: boolean;
  token: string;
  onNavigate: (page: "Topology" | "Nodes") => void;
}

export function OverviewPage({ token, isAdmin, onNavigate }: OverviewPageProps) {
  const { polling, t } = usePreferences();
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const indicators = useNodeIndicators(nodes, token, isAdmin);
  const [samples, setSamples] = useState<NodeSample[]>([]);
  const [rates, setRates] = useState<Record<string, NodeRate>>({});
  const [topology, setTopology] = useState<TopologySnapshot | null>();
  const [telemetryError, setTelemetryError] = useState("");
  const [topologyError, setTopologyError] = useState("");
  const error = telemetryError || topologyError;
  const [nodesUnavailable, setNodesUnavailable] = useState(false);
  const [loading, setLoading] = useState(true);
  const [updatedAt, setUpdatedAt] = useState<Date | null>(null);

  useEffect(() => {
    const readFleet = fleetTelemetryReader(token);
    const refresh = async (signal: AbortSignal) => {
      try {
        const nodeItems = await getNodes(token, signal);
        const currentNodes = nodeItems.filter((node) => node.status !== "rejected");
        if (signal.aborted) return;
        setNodes(previous => previous.length ? previous : currentNodes);
        const records = await readFleet(currentNodes.map(node => node.id), signal);
        const observationResults = currentNodes.map(node => {
          const { observations, inventory } = records.get(node.id)!;
          return { sample: { node, observations }, rate: nodeRate(observations, inventory?.networkInterfaces ?? []) };
        });
        if (!signal.aborted) {
          setNodes(currentNodes);
          setSamples(observationResults.map((result) => result.sample));
          setRates(Object.fromEntries(observationResults.map((result) => [result.sample.node.id, result.rate])));
          setNodesUnavailable(false);
          setUpdatedAt(new Date());
          setTelemetryError("");
        }
      } catch (cause) {
        if (!signal.aborted) {
          setNodesUnavailable(true);
          setTelemetryError(cause instanceof Error ? cause.message : t("无法读取集群概览", "Unable to load cluster overview"));
        }
        return false;
      } finally {
        if (!signal.aborted) setLoading(false);
      }
    };
    return pollWhileVisible(refresh, polling);
  }, [token, polling, t]);

  useEffect(() => pollWhileVisible(async signal => {
    try {
      const snapshot = await getTopology(token, undefined, signal);
      if (!signal.aborted) {
        setTopology(snapshot);
        setTopologyError("");
      }
    } catch (cause) {
      if (signal.aborted) return;
      if (cause instanceof Error && cause.message === "No topology snapshot has been reported yet") {
        setTopology(null);
        setTopologyError("");
        return;
      }
      setTopologyError(cause instanceof Error ? cause.message : t("无法读取集群拓扑", "Unable to load cluster topology"));
      return false;
    }
  }, polling), [polling, t, token]);

  const [freshnessTick, setFreshnessTick] = useState(0);
  useEffect(() => {
    const now = Date.now();
    let next = Infinity;
    for (const { observations } of samples) {
      const latest = observations[0];
      if (!latest) continue;
      for (const timestamp of [latest.observedAt, latest.receivedAt ?? latest.observedAt]) {
        const at = Date.parse(timestamp);
        for (const boundary of [at - 30_000, at + 180_001]) {
          if (boundary > now) next = Math.min(next, boundary);
        }
      }
    }
    if (!Number.isFinite(next)) return;
    const timer = window.setTimeout(() => setFreshnessTick(tick => tick + 1), next - now);
    return () => window.clearTimeout(timer);
  }, [samples, freshnessTick]);
  const now = Date.now();
  const measured = samples.filter(sample => !telemetryState(sample, now, nodesUnavailable, t));
  const usedCPU = measured.reduce((sum, { observations }) => sum + observations[0].usedMilliCpu, 0);
  const measuredCPU = measured.reduce((sum, { node }) => sum + node.capacity.milliCpu, 0);
  const usedMemory = measured.reduce((sum, { observations }) => sum + observations[0].usedMemoryBytes, 0);
  const measuredMemory = measured.reduce((sum, { node }) => sum + node.capacity.memoryBytes, 0);
  const network = aggregateInterfaceRates(measured.map(sample => sample.node), rates);
  const links = useMemo(() => buildObservedLinks(nodes, rates, topology ?? null, {}), [nodes, rates, topology]);
  const loadedNodes = measured.map((sample) => ({
    ...sample,
    cpu: percentage(sample.observations[0].usedMilliCpu, sample.node.capacity.milliCpu),
    memory: percentage(sample.observations[0].usedMemoryBytes, sample.node.capacity.memoryBytes),
  })).sort((left, right) => Math.max(right.cpu, right.memory) - Math.max(left.cpu, left.memory)).slice(0, 5);

  const ready = nodes.filter((node) => node.status === "ready").length;
  const pending = nodes.filter((node) => node.status === "pending_approval").length;

  return <section>
    <header className="page-header">
      <div>
        <h1>{t("集群概览", "Cluster overview")}</h1>
      </div>
      <div className={`live-indicator ${error ? "live-indicator--warning" : ""}`}><span />{error ? t("数据刷新异常", "Refresh failed") : updatedAt ? `${t("更新于", "Updated at")} ${updatedAt.toLocaleTimeString()}` : t("正在连接", "Connecting")}</div>
    </header>

    {error && <p className="error-banner" role="alert">{error}</p>}

    <section className="metrics-grid" aria-label={t("集群指标", "Cluster metrics")}>
      <MetricCard label={t("纳管节点", "Managed nodes")} value={loading && nodes.length === 0 ? "—" : `${ready} / ${nodes.length}`} detail={pending ? t(`${pending} 个等待审批`, `${pending} waiting for approval`) : t("就绪 / 总数", "Ready / total")} />
      <MetricCard label={t("CPU 利用率", "CPU utilization")} value={measuredCPU > 0 ? formatWholePercent(percentage(usedCPU, measuredCPU)) : "—"} detail={t(`采样节点 ${measured.length}/${nodes.length}`, `Sampled nodes ${measured.length}/${nodes.length}`)} tone="violet" progress={percentage(usedCPU, measuredCPU)} />
      <MetricCard label={t("内存利用率", "Memory utilization")} value={measuredMemory > 0 ? formatWholePercent(percentage(usedMemory, measuredMemory)) : "—"} detail={t(`采样节点 ${measured.length}/${nodes.length} · 已用 ${formatBytes(usedMemory)}`, `Sampled nodes ${measured.length}/${nodes.length} · ${formatBytes(usedMemory)} used`)} tone="amber" progress={percentage(usedMemory, measuredMemory)} />
      <MetricCard label={t("接口发送速率", "Interface transmit rate")} value={network.transmittedBits === undefined ? "—" : formatBitRate(network.transmittedBits)} detail={t(`接口接收速率 ${network.receivedBits === undefined ? "—" : formatBitRate(network.receivedBits)}`, `Interface receive rate ${network.receivedBits === undefined ? "—" : formatBitRate(network.receivedBits)}`)} />
    </section>

    <section className="content-grid">
      <article className="panel overview-topology">
        <div className="panel-heading">
          <div><h2>{t("节点连接", "Node links")}</h2></div>
          <button className="text-button" type="button" onClick={() => onNavigate("Topology")}>{t("查看完整拓扑", "View full topology")} <span aria-hidden="true">→</span></button>
        </div>
        <div className="overview-graph">
          {nodes.length > 0 ? <NodeTopologyGraph nodes={nodes} links={links} indicators={indicators} compact onSelect={(selection) => onNavigate(selection.kind === "node" ? "Nodes" : "Topology")} /> : <div className="compact-empty">{loading ? t("正在读取节点…", "Loading nodes…") : t("尚无已加入节点", "No enrolled nodes")}</div>}
        </div>
        {nodes.length > 0 && <div className="graph-footnote"><span>{t(`${nodes.length} 个节点 · ${links.length} 条连接`, `${nodes.length} nodes · ${links.length} links`)}</span>{topology !== undefined && !links.length && <span>{t("暂无节点连接数据", "No node links available")}</span>}</div>}
      </article>

      <article className="panel load-panel">
        <div className="panel-heading">
          <div><h2>{t("负载最高节点", "Highest-load nodes")}</h2></div>
          <button className="icon-button" type="button" aria-label={t("管理节点", "Manage nodes")} onClick={() => onNavigate("Nodes")}>↗</button>
        </div>
        <div className="node-list">
          {loadedNodes.map(({ node, observations, cpu, memory }) => <div className="node-row" key={node.id}>
            <div className="node-identity"><span className={`state-dot state-dot--${indicators[node.id].tone}`} role="img" aria-label={indicators[node.id].label} title={indicators[node.id].detail} /><div><strong>{nodeDisplayName(node)}</strong><span>{node.architecture} · {relativeTime(node.lastSeenAt)}</span></div></div>
            <div className="dual-load">
              <div><span>CPU</span><i><b style={{ width: `${cpu}%` }} /></i><strong>{observations[0] ? formatWholePercent(cpu) : "—"}</strong></div>
              <div><span>RAM</span><i><b style={{ width: `${memory}%` }} /></i><strong>{observations[0] ? formatWholePercent(memory) : "—"}</strong></div>
            </div>
          </div>)}
          {!loading && loadedNodes.length === 0 && <div className="compact-empty">{t("还没有节点遥测数据", "No node telemetry is available yet")}</div>}
        </div>
      </article>
    </section>
    <NodeHeatmaps now={now} samples={samples} loading={loading} failed={nodesUnavailable} />
  </section>;
}
