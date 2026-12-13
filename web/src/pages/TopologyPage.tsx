import { telemetryState } from "../lib/telemetry-state";
import { fleetTelemetryReader } from "../lib/fleet-telemetry";
import type { NodeIndicator } from "../lib/node-status";
import { effectiveNodeRoles, nodeDisplayName, nodeRoleLabel } from "../lib/node-name";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { getNodes, getTopology } from "../api/client";
import type { ClusterNode, NetworkInterfaceSnapshot, NetworkPathProbe, NodeResourceObservation, TopologyNeighbor, TopologyRoute, TopologySnapshot } from "../api/contracts";
import { pollWhileVisible } from "../lib/telemetry-polling";
import { formatBitRate, formatLastUpdate, relativeTime } from "../lib/format";
import { usePreferences } from "../app/preferences";

interface Position { x: number; y: number }
interface InterfaceRate { name: string; addresses: string[]; receivedBits?: number; transmittedBits?: number; speedBits?: number }
export interface NodeRate { receivedBits?: number; transmittedBits?: number; observedAt?: string; interfaces: InterfaceRate[] }
export interface ManagedLink {
  id: string;
  source: ClusterNode;
  target: ClusterNode;
  negotiatedBits?: number;
  latencyMicros?: number;
  primaryInterface?: string;
  primaryPath?: string;
  fallbackInterfaces: string[];
  fallbackPaths: string[];
  fallback: "none" | "available" | "active";
  observedAt?: string;
  health: "healthy" | "attention" | "offline";
}
type Selection = { kind: "node" | "link"; id: string } | null;
export function TopologyPage({ token }: { token: string }) {
  const { polling, t } = usePreferences();
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const [rates, setRates] = useState<Record<string, NodeRate>>({});
  const [topology, setTopology] = useState<TopologySnapshot | null>(null);
  const [selection, setSelection] = useState<Selection>(null);
  const [lastRefreshedAt, setLastRefreshedAt] = useState("");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const strongestPrimary = useRef<Record<string, { capacity: number; path: string }>>({});

  const readFleet = useMemo(() => fleetTelemetryReader(token), [token]);
  const load = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const [nodeItems, snapshot] = await Promise.all([
        getNodes(token, signal),
        getTopology(token, undefined, signal).catch((cause) => {
          if (cause instanceof Error && cause.message === "No topology snapshot has been reported yet") return null;
          throw cause;
        }),
      ]);
      const registered = nodeItems.filter((node) => node.status !== "rejected")
        .sort((left, right) => Date.parse(left.createdAt) - Date.parse(right.createdAt) || left.id.localeCompare(right.id));
      const records = await readFleet(registered.map(node => node.id), signal);
      const measurements = registered.map(node => {
        const {observations, inventory} = records.get(node.id)!;
        return [node.id, nodeRate(telemetryState({node, observations}, Date.now(), false, t) ? [] : observations, inventory?.networkInterfaces ?? [])] as const;
      });
      if (signal?.aborted) return;
      setNodes(registered);
      setRates(Object.fromEntries(measurements));
      setTopology(snapshot);
      setLastRefreshedAt(new Date().toISOString());
      setError("");
    } catch (cause) {
      if (!signal?.aborted) setError(cause instanceof Error ? cause.message : t("无法读取节点拓扑", "Unable to load node topology"));
      return false;
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [token, t, readFleet]);

  useEffect(() => pollWhileVisible(load, polling), [load, polling]);

  const links = useMemo(() => buildObservedLinks(nodes, rates, topology, strongestPrimary.current), [nodes, rates, topology]);
  useEffect(() => {
    for (const link of links) {
      if (link.health === "offline") continue;
      const current = strongestPrimary.current[link.id];
      if (!current || (link.negotiatedBits ?? 0) >= current.capacity) {
        strongestPrimary.current[link.id] = { capacity: link.negotiatedBits ?? 0, path: link.primaryPath ?? link.primaryInterface ?? "" };
      }
    }
  }, [links]);
  const selectedNode = selection?.kind === "node" ? nodes.find((node) => node.id === selection.id) ?? null : null;
  const selectedLink = selection?.kind === "link" ? links.find((link) => link.id === selection.id) ?? null : null;
  const readyNodes = nodes.filter((node) => node.status === "ready").length;
  const healthyLinks = links.filter((link) => link.health === "healthy").length;
  const [linkPage, setLinkPage] = useState(0);
  const listPage = Math.min(linkPage, Math.max(0, Math.ceil(links.length / 50) - 1));
  const currentRate = aggregateInterfaceRates(nodes, rates);

  return <section>
    <header className="page-header">
      <div><h1>{t("网络拓扑", "Network topology")}</h1></div>
      <div className={`live-indicator ${error ? "live-indicator--warning" : ""}`} title={error || undefined}><span />{formatLastUpdate(lastRefreshedAt, t)}</div>
    </header>
    {error && <p className="error-banner" role="alert">{error}</p>}
    {loading && nodes.length === 0 ? <TopologyAwaiting t={t} /> : nodes.length === 0 ? <TopologyEmpty t={t} /> : <>
      <div className="topology-metrics topology-metrics--managed">
        <TopologyMetric label={t("已加入节点", "Enrolled nodes")} value={nodes.length} />
        <TopologyMetric label={t("当前就绪", "Currently ready")} value={`${readyNodes} / ${nodes.length}`} tone={readyNodes < nodes.length ? "attention" : undefined} />
        <TopologyMetric label={t("节点连接", "Node links")} value={links.length} />
        <TopologyMetric label={t("健康连接", "Healthy links")} value={`${healthyLinks} / ${links.length}`} tone={healthyLinks < links.length ? "attention" : undefined} />
        <TopologyMetric label={t("接口发送速率", "Interface transmit rate")} value={formatRate(currentRate.transmittedBits, t)} />
        <TopologyMetric label={t("接口接收速率", "Interface receive rate")} value={formatRate(currentRate.receivedBits, t)} />
      </div>
      <div className="topology-workspace">
        <div className="topology-stage">
          <div className="graph-toolbar graph-toolbar--managed"><span><i className="graph-key graph-key--healthy" />{t("连接正常", "Healthy")}</span><span><i className="graph-key graph-key--attention" />{t("节点受限", "Node restricted")}</span><span><i className="graph-key graph-key--offline" />{t("连接不可用", "Unavailable")}</span><small>{t("选择连接查看接口和路径", "Select a link to inspect its interfaces and paths")}</small></div>
          <NodeTopologyGraph nodes={nodes} links={links} selection={selection} onSelect={setSelection} />
          <div className="graph-footnote"><span>{t(`${nodes.length} 个已加入节点`, `${nodes.length} enrolled nodes`)}</span><span>{formatLastUpdate(lastRefreshedAt, t)}</span></div>
        </div>
        <TopologyInspector node={selectedNode} link={selectedLink} rate={selectedNode ? rates[selectedNode.id] : undefined} t={t} />
      </div>
      <article className="topology-list managed-link-list">
        <header><div><h2>{t("链路与路径选择", "Links and path selection")}</h2></div><small>{t("最新采样", "Latest sample")}</small></header>
        {links.length > 50 && <PageControls page={listPage} total={Math.ceil(links.length / 50)} change={setLinkPage} />}
        {links.slice(listPage * 50, (listPage + 1) * 50).map((link) => <button type="button" key={link.id} onClick={() => setSelection({ kind: "link", id: link.id })}>
          <strong>{nodeDisplayName(link.source)} <b>↔</b> {nodeDisplayName(link.target)}</strong><span>{linkPathLabel(link, t)} · {negotiatedLabel(link, t, t("协商", "negotiated"))}</span>
          <small>{fallbackLabel(link, t)}{link.fallbackPaths.length ? t(` · 备用：${link.fallbackPaths.join("；")}`, ` · fallback: ${link.fallbackPaths.join("; ")}`) : ""}</small>
        </button>)}
      </article>
    </>}
  </section>;
}

interface GraphProps {
  nodes: ClusterNode[]; links: ManagedLink[]; selection?: Selection;
  onSelect: (selection: NonNullable<Selection>) => void; compact?: boolean; indicators?: Record<string, NodeIndicator>;
}

function PageControls({page, total, change}: {page: number; total: number; change: (value: number) => void}) {
  const {t} = usePreferences();
  return <span className="topology-pager">
    <button type="button" disabled={page === 0} onClick={() => change(page - 1)} aria-label={t("上一页", "Previous page")}>‹</button>
    <small>{page + 1} / {total}</small>
    <button type="button" disabled={page + 1 >= total} onClick={() => change(page + 1)} aria-label={t("下一页", "Next page")}>›</button>
  </span>;
}

export function NodeTopologyGraph(props: GraphProps) {
  const {t} = usePreferences();
  const [mode, setMode] = useState<"nodes" | "links">("nodes");
  const [page, setPage] = useState(0);
  const {nodes, links} = props;
  const paginated = nodes.length > 48 || links.length > 96;
  const showLinks = mode === "links" && links.length > 0;
  const count = showLinks ? links.length : nodes.length;
  const total = Math.max(1, Math.ceil(count / 24));
  const current = Math.min(page, total - 1);
  const subset = useMemo(() => {
    if (!paginated) return {nodes, links};
    if (showLinks) {
      const visible = links.slice(current * 24, (current + 1) * 24);
      const ids = new Set(visible.flatMap(link => [link.source.id, link.target.id]));
      return {nodes: nodes.filter(node => ids.has(node.id)), links: visible};
    }
    const visible = nodes.slice(current * 24, (current + 1) * 24);
    const ids = new Set(visible.map(node => node.id));
    return {nodes: visible, links: links.filter(link => ids.has(link.source.id) && ids.has(link.target.id))};
  }, [paginated, showLinks, current, nodes, links]);
  return <>
    {paginated && <div className="topology-paging">
      <select aria-label={t("拓扑分页方式", "Topology grouping")} value={showLinks ? "links" : "nodes"} onChange={event => {
        setMode(event.target.value === "links" ? "links" : "nodes"); setPage(0);
      }}>
        <option value="nodes">{t("按节点浏览", "Browse nodes")}</option>
        {links.length > 0 && <option value="links">{t("按连接浏览", "Browse links")}</option>}
      </select>
      <PageControls page={current} total={total} change={setPage} />
    </div>}
    <TopologyDiagram {...props} {...subset} />
  </>;
}

function TopologyDiagram({ nodes, links, selection = null, onSelect, indicators, compact = false }: GraphProps) {
  const { t } = usePreferences();
  const graphRef = useRef<SVGSVGElement>(null);
  const [scale, setScale] = useState(1);
  const width = compact ? 640 : 960, height = compact ? 320 : 540;
  useEffect(() => {
    const graph = graphRef.current;
    if (!graph) return;
    const observer = new ResizeObserver(([entry]) => {
      if (entry.contentRect.width > 0 && entry.contentRect.height > 0) {
        setScale(Math.min(entry.contentRect.width / width, entry.contentRect.height / height));
      }
    });
    observer.observe(graph);
    return () => observer.disconnect();
  }, [width, height]);
  const density = Math.max(.8, Math.min(1, Math.sqrt(4 / Math.max(1, nodes.length))));
  const fontSize = Math.max(8, Math.min(18, (compact ? 12 : 13) * density / scale));
  const positions = useMemo(() => layoutNodes(nodes, compact), [nodes, compact]);
  const selectedNode = selection?.kind === "node" ? nodes.find((node) => node.id === selection.id) : null;
  const selectedLink = selection?.kind === "link" ? links.find((link) => link.id === selection.id) : null;
  return <svg ref={graphRef} className={`topology-graph${compact ? " topology-graph--compact" : ""}`} viewBox={compact ? "0 0 640 320" : "0 0 960 540"} role="group" aria-label={t("XIRANG 节点网络拓扑", "XIRANG node network topology")}>
            {links.map((link) => {
              const source = positions[link.source.id], target = positions[link.target.id];
              const midpoint = { x: (source.x + target.x) / 2, y: (source.y + target.y) / 2 };
              const dense = links.length > 32;
              const otherMidpoints = dense ? [] : links.filter((other) => other.id !== link.id).map((other) => ({ x: (positions[other.source.id].x + positions[other.target.id].x) / 2, y: (positions[other.source.id].y + positions[other.target.id].y) / 2 }));
              const nearby = otherMidpoints.filter((point) => Math.abs(point.y - midpoint.y) < fontSize * 3);
              const labelWidth = Math.max(60, Math.min(compact ? 170 : 230, ...nearby.map((point) => Math.abs(point.x - midpoint.x) - 10)));
              const capacity = fitGraphLabel(negotiatedLabel(link, t, t("协商", "Negotiated")), fontSize, labelWidth);
              const fallback = fitGraphLabel(link.fallback === "active" ? t("主链路失效", "Primary link failed") : fallbackAvailableLabel(link.fallbackInterfaces.length, t), fontSize, labelWidth);
              return <g key={link.id} className={selectedLink?.id === link.id ? "graph-edge-group selected" : "graph-edge-group"} role="button" tabIndex={0} aria-label={`${t(`连接：${nodeDisplayName(link.source)} ↔ ${nodeDisplayName(link.target)}`, `Link: ${nodeDisplayName(link.source)} ↔ ${nodeDisplayName(link.target)}`)} ${negotiatedLabel(link, t, t("协商", "Negotiated"))}${link.fallback === "none" ? "" : ` ${link.fallback === "active" ? t("主链路失效", "Primary link failed") : fallbackAvailableLabel(link.fallbackInterfaces.length, t)}`}`} aria-pressed={selectedLink?.id === link.id} onClick={() => onSelect({ kind: "link", id: link.id })} onKeyDown={(event) => { if (event.key === "Enter" || event.key === " ") { event.preventDefault(); onSelect({ kind: "link", id: link.id }); } }}>
                <line className="graph-edge-hitbox" x1={source.x} y1={source.y} x2={target.x} y2={target.y} />
                <line className={`graph-edge graph-edge--managed graph-edge--managed-${link.health}`} x1={source.x} y1={source.y} x2={target.x} y2={target.y} />
                {(!dense || selectedLink?.id === link.id) && <><text className="graph-link-capacity" style={{ fontSize: capacity.size }} x={midpoint.x} y={midpoint.y} textAnchor="middle">{capacity.text}</text>
                {link.fallback !== "none" && <text className={`graph-link-fallback graph-link-fallback--${link.fallback}`} style={{ fontSize: fallback.size }} x={midpoint.x} y={midpoint.y + fontSize * 1.65} textAnchor="middle">{fallback.text}</text>}</>}
              </g>;
            })}
            {nodes.map((node) => {
              const position = positions[node.id];
              const management = effectiveNodeRoles(node).includes("management");
              const above = nodes.length > 1 && position.y < height * .45;
              const labelY = above ? -39 - fontSize * 1.65 : 40 + fontSize;
              const labelWidth = Math.max(70, Math.min(compact ? 170 : 230, position.x * 2 - 12, (width - position.x) * 2 - 12));
              const name = fitGraphLabel(nodeDisplayName(node), fontSize, labelWidth);
              const roles = fitGraphLabel(roleText(node, t), fontSize * .95, labelWidth);
              return <g className={`graph-vertex graph-vertex--managed graph-vertex--state-${indicators?.[node.id]?.tone ?? nodeVisualState(node)}${selectedNode?.id === node.id ? " selected" : ""}`} key={node.id} transform={`translate(${position.x} ${position.y})`} role="button" tabIndex={0} aria-label={`${management ? "CTRL" : "NODE"} ${nodeDisplayName(node)} ${roleText(node, t)}`} aria-pressed={selectedNode?.id === node.id} onClick={() => onSelect({ kind: "node", id: node.id })} onKeyDown={(event) => { if (event.key === "Enter" || event.key === " ") { event.preventDefault(); onSelect({ kind: "node", id: node.id }); } }}>
                <title>{nodeDisplayName(node)} · {roleText(node, t)}{indicators && ` · ${indicators[node.id].detail}`}</title><circle className="graph-vertex-halo" r="39" /><circle r="27" /><text style={{ fontSize: Math.min(13, fontSize) }} textAnchor="middle" y="3">{management ? "CTRL" : "NODE"}</text>
                <text className="graph-label" style={{ fontSize: name.size }} textAnchor="middle" y={labelY}>{name.text}</text>
                <text className="graph-node-rate" style={{ fontSize: roles.size }} textAnchor="middle" y={labelY + fontSize * 1.65}>{roles.text}</text>
              </g>;
            })}
          </svg>;
}

function TopologyInspector({ node, link, rate, t }: { node: ClusterNode | null; link: ManagedLink | null; rate?: NodeRate; t: (zh: string, en: string) => string }) {
  if (link) return <aside className="topology-inspector"><span className="eyebrow">{t("连接详情", "Link details")}</span><h2>{nodeDisplayName(link.source)} ↔ {nodeDisplayName(link.target)}</h2><div className={`health-badge health-badge--managed-${link.health}`}><i />{linkHealthLabel(link.health, t)}</div><dl>
    <div><dt>{t("主接口", "Primary interface")}</dt><dd>{link.health === "offline" ? unavailableLabel(t) : link.primaryInterface ?? t("等待识别", "Pending detection")}</dd></div><div><dt>{t("协商速率", "Negotiated rate")}</dt><dd>{formatLinkRate(link, link.negotiatedBits, t)}</dd></div>
    <div><dt>{t("Ping 延迟", "Ping latency")}</dt><dd>{link.health === "offline" ? unavailableLabel(t) : formatLatency(link.latencyMicros, t)}</dd></div>
    <div><dt>Fallback</dt><dd>{fallbackLabel(link, t)}</dd></div><div><dt>{t("备用接口", "Fallback interfaces")}</dt><dd>{link.fallbackInterfaces.join(t("、", ", ")) || t("无", "None")}</dd></div>
    <div><dt>{t("最新采样", "Latest sample")}</dt><dd>{link.observedAt ? relativeTime(link.observedAt) : t("等待遥测", "Waiting for telemetry")}</dd></div>
  </dl></aside>;
  if (node) return <aside className="topology-inspector"><span className="eyebrow">{t("节点详情", "Node details")}</span><h2>{nodeDisplayName(node)}</h2><div className={`vertex-kind vertex-kind--managed-${nodeVisualState(node)}`}>{node.status}</div><dl>
    <div><dt>{t("角色", "Roles")}</dt><dd>{roleText(node, t)}</dd></div><div><dt>{t("架构", "Architecture")}</dt><dd>{node.architecture}</dd></div><div><dt>{t("接收速率", "Receive rate")}</dt><dd>{nodeAccessUnavailable(node) ? unavailableLabel(t) : formatRate(rate?.receivedBits, t)}</dd></div><div><dt>{t("发送速率", "Transmit rate")}</dt><dd>{nodeAccessUnavailable(node) ? unavailableLabel(t) : formatRate(rate?.transmittedBits, t)}</dd></div><div><dt>{t("最后在线", "Last seen")}</dt><dd>{relativeTime(node.lastSeenAt)}</dd></div>
  </dl></aside>;
  return <aside className="topology-inspector topology-inspector--empty"><div className="inspector-symbol">⌖</div><h2>{t("检查节点或连接", "Inspect a node or link")}</h2><p>{t("点击图中的节点或连接查看当前状态。", "Select a node or link in the graph to inspect its current state.")}</p></aside>;
}

export function nodeRate(observations: NodeResourceObservation[], inventory: NetworkInterfaceSnapshot[]): NodeRate {
  const current = observations[0], previous = observations[1];
  if (!current || !previous) return { observedAt: current?.observedAt, interfaces: inventory.map((item) => ({ name: item.name, addresses: item.addresses ?? [], speedBits: item.speedBitsPerSecond })) };
  const seconds = (Date.parse(current.observedAt) - Date.parse(previous.observedAt)) / 1000;
  const byName = new Map(inventory.map((item) => [item.name, item]));
  const names = new Set([...Object.keys(current.interfaceCounters ?? {}), ...inventory.map((item) => item.name)]);
  const interfaces = [...names].map((name) => {
    const now = current.interfaceCounters?.[name], before = previous.interfaceCounters?.[name], info = byName.get(name);
    const valid = seconds > 0 && now && before && now.receivedBytes >= before.receivedBytes && now.transmittedBytes >= before.transmittedBytes;
    return { name, addresses: info?.addresses ?? [], speedBits: info?.speedBitsPerSecond, receivedBits: valid ? (now.receivedBytes - before.receivedBytes) * 8 / seconds : undefined, transmittedBits: valid ? (now.transmittedBytes - before.transmittedBytes) * 8 / seconds : undefined };
  }).filter((item) => item.name !== "lo");
  return {
    receivedBits: interfaces.some(item => item.receivedBits !== undefined) ? interfaces.reduce((sum, item) => sum + (item.receivedBits ?? 0), 0) : undefined,
    transmittedBits: interfaces.some(item => item.transmittedBits !== undefined) ? interfaces.reduce((sum, item) => sum + (item.transmittedBits ?? 0), 0) : undefined,
    observedAt: current.observedAt, interfaces,
  };
}

function groupBy<T>(items: readonly T[], key: (item: T) => string) {
  const groups = new Map<string, T[]>();
  for (const item of items) {
    const id = key(item), group = groups.get(id);
    if (group) group.push(item);
    else groups.set(id, [item]);
  }
  return groups;
}

export function buildObservedLinks(nodes: ClusterNode[], rates: Record<string, NodeRate>, topology: TopologySnapshot | null, previousPrimary: Record<string, { capacity: number; path: string }>): ManagedLink[] {
  if (nodes.length < 2 || !topology) return [];
  const links: ManagedLink[] = [];
  const positions = new Map(nodes.map((node, index) => [node.id, index]));
  const candidates = nodes.map(() => new Set<number>());
  function connect(left?: number, right?: number) {
    if (left !== undefined && right !== undefined && left !== right) candidates[Math.min(left, right)].add(Math.max(left, right));
  }
  const key = (a: string, b: string) => a < b ? a + "\0" + b : b + "\0" + a;
  const probes = groupBy(topology.pathProbes ?? [], probe => key(probe.nodeId, probe.targetNodeId));
  for (const probe of topology.pathProbes ?? []) {
    if (probe.reachable) connect(positions.get(probe.nodeId), positions.get(probe.targetNodeId));
  }
  const addresses = new Map<string, number[]>();
  nodes.forEach((node, index) => {
    for (const iface of rates[node.id]?.interfaces ?? []) for (const address of iface.addresses) {
      const ip = addressOnly(address);
      const peers = addresses.get(ip);
      if (peers) peers.push(index);
      else addresses.set(ip, [index]);
    }
  });
  const neighbors = groupBy(topology.neighbors ?? [], item => item.nodeId);
  for (const entry of topology.neighbors ?? []) {
    if (usableNeighborState(entry.state)) for (const peer of addresses.get(addressOnly(entry.address)) ?? []) connect(positions.get(entry.nodeId), peer);
  }
  const routes = groupBy((topology.routes ?? []).filter(r => r.destination !== "0.0.0.0/0" && r.destination !== "::/0"), r => r.nodeId);
  if (routes.size) {
    const ipv4 = [...addresses.keys()].flatMap(address => {
      const value = ipv4Number(address);
      return value === undefined ? [] : [{ value, address }];
    }).sort((a, b) => a.value - b.value);
    for (const [nodeId, entries] of routes) {
      const source = positions.get(nodeId);
      if (source === undefined) continue;
      const destinations = new Set(entries.map(route => route.destination));
      // Route evidence must be reciprocal. The earlier endpoint alone therefore
      // supplies every required candidate; discoverPaths verifies both interfaces.
      const match = (address: string) => {
        for (const peer of addresses.get(address) ?? []) if (peer > source && routes.has(nodes[peer].id)) connect(source, peer);
      };
      for (const destination of destinations) {
        const range = ipv4RouteRange(destination);
        if (!range) {
          if (exactRoute(destination)) match(addressOnly(destination));
          continue;
        }
        let low = 0, high = ipv4.length;
        while (low < high) {
          const mid = Math.floor((low + high) / 2);
          if (ipv4[mid].value < range.start) low = mid + 1;
          else high = mid;
        }
        for (let i = low; i < ipv4.length && ipv4[i].value <= range.end; i++) match(ipv4[i].address);
      }
    }
  }

  const selections = new Map<string, NonNullable<TopologySnapshot["pathSelections"]>[number]>();
  for (const selection of topology.pathSelections ?? []) {
    const pair = key(selection.sourceId, selection.targetId);
    if (!selections.has(pair)) selections.set(pair, selection);
  }
  const edges = new Map<string, TopologySnapshot["edges"][number]>();
  const failedCapacity = new Map<string, number>();
  for (const edge of topology.edges) {
    if (!edges.has(edge.id)) edges.set(edge.id, edge);
    if (edge.health !== "critical") continue;
    const pair = key(edge.sourceId, edge.targetId);
    failedCapacity.set(pair, Math.max(failedCapacity.get(pair) ?? 0, edge.capacityBits ?? 0));
  }
  for (let i = 0; i < nodes.length; i++) {
    for (const j of [...candidates[i]].sort((a, b) => a - b)) {
      const source = nodes[i], target = nodes[j];
      const pair = key(source.id, target.id);
      const paths = discoverPaths(source, target, rates[source.id]?.interfaces ?? [], rates[target.id]?.interfaces ?? [],
        routes, neighbors, probes.get(pair) ?? []);
      const selection = selections.get(pair);
      const selectedEdge = selection ? edges.get(selection.primaryEdgeId) : undefined;
      const selectedIndex = selectedEdge ? paths.findIndex((path) => pathMatchesEdge(path, selectedEdge, source.id)) : 0;
      const selected = paths[selectedIndex >= 0 ? selectedIndex : 0];
      if (!selected) continue;
      const fallbacks = paths.filter((_, index) => index !== (selectedIndex >= 0 ? selectedIndex : 0));
      const linkID = `${source.id}:${target.id}`;
      const health = linkHealth(source, target);
      const accessible = health !== "offline";
      const primaryFailed = (failedCapacity.get(pair) ?? 0) > (selected.capacityBits ?? 0) || (previousPrimary[linkID]?.capacity ?? 0) > (selected.capacityBits ?? 0);
      links.push({
        id: linkID, source, target,
        negotiatedBits: accessible ? selected.capacityBits : undefined, latencyMicros: accessible ? selected.latencyMicros : undefined,
        primaryInterface: accessible ? interfacePathLabel(selected) : undefined,
        primaryPath: accessible ? pathLabel(selected) : undefined,
        fallbackInterfaces: accessible ? fallbacks.map(interfacePathLabel) : [],
        fallbackPaths: accessible ? fallbacks.map((item) => `${pathLabel(item)} (${formatRate(item.capacityBits)} · ${formatLatency(item.latencyMicros)})`) : [],
        fallback: accessible ? primaryFailed ? "active" : fallbacks.length ? "available" : "none" : "none",
        observedAt: newestTimestamp(rates[source.id]?.observedAt, rates[target.id]?.observedAt),
        health,
      });
    }
  }
  return links;
}

export function aggregateInterfaceRates(nodes: ClusterNode[], rates: Record<string, NodeRate>) {
  let receivedBits: number | undefined;
  let transmittedBits: number | undefined;
  for (const node of nodes) {
    if (nodeAccessUnavailable(node)) continue;
    const rate = rates[node.id];
    if (rate?.receivedBits !== undefined) receivedBits = (receivedBits ?? 0) + rate.receivedBits;
    if (rate?.transmittedBits !== undefined) transmittedBits = (transmittedBits ?? 0) + rate.transmittedBits;
  }
  return { receivedBits, transmittedBits };
}

interface DiscoveredPath {
  id: string;
  source: InterfaceRate;
  target: InterfaceRate;
  capacityBits?: number;
  latencyMicros?: number;
  sourceAddress?: string;
  targetAddress?: string;
}

function discoverPaths(
  sourceNode: ClusterNode,
  targetNode: ClusterNode,
  sourceInterfaces: InterfaceRate[],
  targetInterfaces: InterfaceRate[],
  routes: Map<string, TopologyRoute[]>,
  neighbors: Map<string, TopologyNeighbor[]>,
  probes: NetworkPathProbe[],
): DiscoveredPath[] {
  const measured = measuredPaths(sourceNode, targetNode, sourceInterfaces, targetInterfaces, probes);
  if (measured.length > 0) return sortPaths(measured);
  const paths: DiscoveredPath[] = [];
  for (const source of sourceInterfaces) for (const target of targetInterfaces) {
    if (source.name === "lo" || target.name === "lo") continue;
    const directNeighbors = hasNeighborEvidence(sourceNode.id, source, target, neighbors.get(sourceNode.id) ?? []) &&
      hasNeighborEvidence(targetNode.id, target, source, neighbors.get(targetNode.id) ?? []);
    const bidirectionalRoutes = hasRouteEvidence(sourceNode.id, source, target, routes.get(sourceNode.id) ?? []) &&
      hasRouteEvidence(targetNode.id, target, source, routes.get(targetNode.id) ?? []);
    if (!directNeighbors && !bidirectionalRoutes) continue;
    paths.push(makePath(source, target));
  }
  return sortPaths(paths);
}

function measuredPaths(
  sourceNode: ClusterNode,
  targetNode: ClusterNode,
  sourceInterfaces: InterfaceRate[],
  targetInterfaces: InterfaceRate[],
  probes: NetworkPathProbe[],
) {
  const paths = new Map<string, DiscoveredPath>();
  for (const probe of probes) {
    if (!probe.reachable) continue;
    const forward = probe.nodeId === sourceNode.id && probe.targetNodeId === targetNode.id;
    const reverse = probe.nodeId === targetNode.id && probe.targetNodeId === sourceNode.id;
    if (!forward && !reverse) continue;
    const sourceName = forward ? probe.sourceInterface : probe.targetInterface;
    const targetName = forward ? probe.targetInterface : probe.sourceInterface;
    const source = sourceInterfaces.find((item) => item.name === sourceName);
    const target = targetInterfaces.find((item) => item.name === targetName);
    if (!source || !target) continue;
    const path = makePath(source, target);
    if ((probe.sourceSpeedBitsPerSecond ?? 0) > 0 && (probe.targetSpeedBitsPerSecond ?? 0) > 0) {
      path.capacityBits = Math.min(probe.sourceSpeedBitsPerSecond!, probe.targetSpeedBitsPerSecond!);
    } else {
      path.capacityBits = undefined;
    }
    path.latencyMicros = probe.latencyMicros;
    path.sourceAddress = forward ? probe.sourceAddress : probe.targetAddress;
    path.targetAddress = forward ? probe.targetAddress : probe.sourceAddress;
    path.id = `${source.name}:${path.sourceAddress}:${target.name}:${path.targetAddress}`;
    // Retain the fastest observed address pair as evidence for an interface
    // pair. IPv6 privacy/stable addresses on one NIC are not independent
    // fallback links and must not inflate the visible topology.
    const key = `${source.name}\x00${target.name}`;
    const existing = paths.get(key);
    if (!existing || betterMeasuredPath(path, existing)) {
      paths.set(key, path);
    }
  }
  return [...paths.values()];
}

function betterMeasuredPath(left: DiscoveredPath, right: DiscoveredPath) {
  return (left.capacityBits ?? 0) > (right.capacityBits ?? 0) ||
    (left.capacityBits ?? 0) === (right.capacityBits ?? 0) &&
    (left.latencyMicros ?? Number.MAX_SAFE_INTEGER) < (right.latencyMicros ?? Number.MAX_SAFE_INTEGER);
}

function sortPaths(paths: DiscoveredPath[]) {
  return paths.sort((left, right) =>
    (right.capacityBits ?? 0) - (left.capacityBits ?? 0) ||
    (left.latencyMicros ?? Number.MAX_SAFE_INTEGER) - (right.latencyMicros ?? Number.MAX_SAFE_INTEGER) ||
    left.id.localeCompare(right.id));
}

function makePath(source: InterfaceRate, target: InterfaceRate): DiscoveredPath {
  return {
    id: `${source.name}:${target.name}`, source, target,
    capacityBits: source.speedBits && target.speedBits ? Math.min(source.speedBits, target.speedBits) : undefined,
  };
}

function hasNeighborEvidence(nodeId: string, local: InterfaceRate, remote: InterfaceRate, neighbors: TopologyNeighbor[]) {
  const remoteAddresses = new Set(remote.addresses.map(addressOnly));
  return neighbors.some((neighbor) =>
    neighbor.nodeId === nodeId && neighbor.interfaceName === local.name &&
    usableNeighborState(neighbor.state) && remoteAddresses.has(addressOnly(neighbor.address)));
}

function hasRouteEvidence(nodeId: string, local: InterfaceRate, remote: InterfaceRate, routes: TopologyRoute[]) {
  return routes.some((route) =>
    route.nodeId === nodeId && route.interfaceName === local.name &&
    route.destination !== "0.0.0.0/0" && route.destination !== "::/0" &&
    remote.addresses.some((address) => routeContainsAddress(route.destination, addressOnly(address))));
}

function usableNeighborState(state: string) {
  return !["failed", "incomplete", "noarp"].includes(state.toLowerCase());
}

function ipv4RouteRange(destination: string) {
  const [network, prefixText] = destination.split("/");
  const prefix = Number(prefixText), ip = ipv4Number(network);
  if (ip === undefined || !(prefix > 0 && prefix <= 32)) return undefined;
  const mask = (0xffffffff << (32 - prefix)) >>> 0;
  const start = (ip & mask) >>> 0;
  return { start, end: start + ((~mask) >>> 0) };
}

function exactRoute(destination: string) {
  const [, prefix] = destination.split("/");
  return prefix === undefined || Number(prefix) === 128;
}

function routeContainsAddress(destination: string, address: string) {
  if (exactRoute(destination)) return addressOnly(destination) === address;
  const range = ipv4RouteRange(destination), ip = ipv4Number(address);
  return !!range && ip !== undefined && range.start <= ip && ip <= range.end;
}

function addressOnly(value: string) { return normalizeAddress(value.split("/")[0]); }
function normalizeAddress(value: string) { return value.trim().toLowerCase(); }
function newestTimestamp(left?: string, right?: string) {
  if (!left) return right;
  if (!right) return left;
  return Date.parse(left) >= Date.parse(right) ? left : right;
}

// "1 fallback links available" was the plural falling out of a template string.
// The Chinese measure word does not inflect, so only the English side branches.
function fallbackAvailableLabel(count: number, t: (zh: string, en: string) => string) {
  return t(`${count} 条备用链路可用`, count === 1 ? "1 fallback link available" : `${count} fallback links available`);
}

function linkRateSampled(link: ManagedLink, rate: number | undefined) {
  return link.health !== "offline" && rate !== undefined;
}

// formatLinkRate returns either a rate or a status phrase, so "Negotiated" was
// running straight into "Waiting for sample" as though it were one sentence.
// A separator keeps the field name and its state readable as two things.
function negotiatedLabel(link: ManagedLink, t: (zh: string, en: string) => string, heading: string) {
  const value = formatLinkRate(link, link.negotiatedBits, t);
  return linkRateSampled(link, link.negotiatedBits) ? `${heading} ${value}` : `${heading} · ${value}`;
}

function ipv4Number(value: string) {
  const parts = value.split(".").map(Number);
  if (parts.length !== 4 || parts.some((part) => !Number.isInteger(part) || part < 0 || part > 255)) return undefined;
  return (((parts[0] << 24) >>> 0) + (parts[1] << 16) + (parts[2] << 8) + parts[3]) >>> 0;
}

function roleText(node: ClusterNode, t: (zh: string, en: string) => string) { return effectiveNodeRoles(node).map((role) => nodeRoleLabel(role, t) ?? role).join(" · "); }
function fallbackLabel(link: ManagedLink, t: (zh: string, en: string) => string) { return link.health === "offline" ? t("节点不可访问，备用链路状态未知", "Node unavailable; fallback status unknown") : link.fallback === "active" ? t("主链路失效，备用链路已接管", "Primary link failed; fallback is active") : link.fallback === "available" ? fallbackAvailableLabel(link.fallbackInterfaces.length, t) : t("无备用链路", "No fallback link"); }
function pathMatchesEdge(path: DiscoveredPath, edge: TopologySnapshot["edges"][number], sourceID: string) {
  const forward = edge.sourceId === sourceID;
  const sourceInterface = forward ? edge.sourceInterface : edge.targetInterface;
  const targetInterface = forward ? edge.targetInterface : edge.sourceInterface;
  return (!sourceInterface || path.source.name === sourceInterface) && (!targetInterface || path.target.name === targetInterface);
}
function nodeAccessUnavailable(node: ClusterNode) { return ["offline", "unreachable", "removed", "rejected"].includes(node.status); }
function linkHealth(source: ClusterNode, target: ClusterNode): ManagedLink["health"] { return nodeAccessUnavailable(source) || nodeAccessUnavailable(target) ? "offline" : source.status === "ready" && target.status === "ready" ? "healthy" : "attention"; }
function nodeVisualState(node: ClusterNode): "ready" | "attention" | "offline" { return nodeAccessUnavailable(node) ? "offline" : node.status === "ready" ? "ready" : "attention"; }
function linkHealthLabel(health: ManagedLink["health"], t: (zh: string, en: string) => string) { return t(health === "healthy" ? "连接正常" : health === "attention" ? "节点受限" : "连接不可用", health === "healthy" ? "Healthy" : health === "attention" ? "Node restricted" : "Unavailable"); }
// Conservative glyph widths keep labels within their allotted space in both
// languages. Full names and rates remain available in accessible labels/details.
function fitGraphLabel(value: string, preferredSize: number, maxWidth: number) {
  const units = (text: string) => Array.from(text).reduce((sum, char) => sum + (/[^\u0000-\u00ff]/.test(char) ? 1 : .65), 0);
  const size = Math.max(preferredSize * .8, Math.min(preferredSize, maxWidth / Math.max(1, units(value))));
  if (units(value) * size <= maxWidth) return { text: value, size };
  const chars = Array.from(value);
  while (chars.length > 1 && units(chars.join("") + "…") * size > maxWidth) chars.pop();
  return { text: chars.join("") + "…", size };
}

function layoutNodes(nodes: ClusterNode[], compact = false): Record<string, Position> {
  const result: Record<string, Position> = {};
  if (!nodes.length) return result;
  const center = compact ? { x: 320, y: 170 } : { x: 480, y: 270 };
  if (nodes.length === 1) {
    result[nodes[0].id] = center;
    return result;
  }
  nodes.forEach((node, index) => {
    const angle = index / nodes.length * Math.PI * 2 - (compact && nodes.length === 2 ? Math.PI : Math.PI / 2);
    result[node.id] = { x: center.x + Math.cos(angle) * (compact ? 205 : 285), y: center.y + Math.sin(angle) * (compact ? 80 : 175) };
  });
  return result;
}
function formatRate(rate?: number, t?: (zh: string, en: string) => string) { return rate === undefined ? (t ? t("等待采样", "Waiting for sample") : "—") : formatBitRate(rate); }
function unavailableLabel(t: (zh: string, en: string) => string) { return t("不可用", "Unavailable"); }
function formatLinkRate(link: ManagedLink, rate: number | undefined, t: (zh: string, en: string) => string) { return link.health === "offline" ? unavailableLabel(t) : formatRate(rate, t); }
function linkPathLabel(link: ManagedLink, t: (zh: string, en: string) => string) { return link.health === "offline" ? t("节点不可访问", "Node unavailable") : link.primaryPath ?? link.primaryInterface ?? t("接口待识别", "Interface pending"); }
function pathLabel(path: DiscoveredPath) {
  const source = path.sourceAddress ? `${path.source.name} ${path.sourceAddress}` : path.source.name;
  const target = path.targetAddress ? `${path.target.name} ${path.targetAddress}` : path.target.name;
  return `${source} ↔ ${target}`;
}
function interfacePathLabel(path: DiscoveredPath) { return `${path.source.name} ↔ ${path.target.name}`; }
function formatLatency(micros?: number, t?: (zh: string, en: string) => string) {
  if (!micros || micros <= 0) return t ? t("等待探测", "Waiting for probe") : "—";
  return micros < 1000 ? `${micros} μs` : `${(micros / 1000).toFixed(micros < 10_000 ? 2 : 1)} ms`;
}
function TopologyAwaiting({ t }: { t: (zh: string, en: string) => string }) { return <div className="topology-awaiting"><span className="pulse-ring" /><strong>{t("正在载入节点", "Loading nodes")}</strong><small>{t("读取节点状态、接口速度与最新网络计数", "Reading node state, interface speed and current network counters")}</small></div>; }
function TopologyEmpty({ t }: { t: (zh: string, en: string) => string }) { return <div className="topology-awaiting"><span className="pulse-ring" /><strong>{t("尚无已加入节点", "No enrolled nodes")}</strong><small>{t("节点完成注册后会出现在此处", "Nodes appear here after enrollment")}</small></div>; }
function TopologyMetric({ label, value, tone }: { label: string; value: number | string; tone?: "attention" }) { return <div className={tone ? `topology-metric--${tone}` : ""}><span>{label}</span><strong>{value}</strong></div>; }
