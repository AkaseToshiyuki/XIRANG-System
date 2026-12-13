import { mapConcurrent } from "./fleet-telemetry";
import { useEffect, useMemo, useState } from "react";
import { ApiRequestError, getAlerts, getNodeHealth, getFleetHealth, watchAlerts } from "../api/client";
import type { Alert, ClusterNode, NodeHealthSnapshot } from "../api/contracts";
import { mergeAlerts } from "./alerts";
import { nodeIndicator } from "./node-status";
import { pollWhileVisible, watchWhileVisible } from "./telemetry-polling";
import { usePreferences } from "../app/preferences";

export function useNodeIndicators(nodes: ClusterNode[], token: string, isAdmin: boolean) {
  const { t, polling } = usePreferences();
  const [alerts, setAlerts] = useState<Alert[]>([]);
  const [alertsReady, setAlertsReady] = useState(false);
  const [health, setHealth] = useState<Record<string, NodeHealthSnapshot | null>>({});
  const ids = nodes.map(node => node.id).sort().join(",");
  useEffect(() => {
    setAlerts([]); setAlertsReady(false); setHealth({});
    if (!ids) return;
    const stopStream = watchWhileVisible(connection =>
      watchAlerts(token, alert => { if (!connection.aborted) setAlerts(current => mergeAlerts(current, [alert])); }, () => undefined, connection));
    const stop = pollWhileVisible(async signal => {
      const loadAlerts = getAlerts(token, true, signal).then(items => {
        if (!signal.aborted) { setAlerts(current => mergeAlerts(current, items)); setAlertsReady(true); }
      }).catch(() => { if (!signal.aborted) setAlertsReady(false); });
      async function loadHealth() {
        if (!isAdmin) return;
        const members = ids.split(",");
        const next: Record<string, NodeHealthSnapshot | null> = {};
        if (members.length < 8) {
          await mapConcurrent(members, 4, async id => {
            try { next[id] = await getNodeHealth(id, token, signal); }
            catch (error) { if (error instanceof ApiRequestError && error.status === 404) next[id] = null; }
          }, signal);
        } else {
          const batches = [];
          for (let i = 0; i < members.length; i += 32) batches.push(members.slice(i, i + 32));
          await mapConcurrent(batches, 4, async batch => {
            try { Object.assign(next, await getFleetHealth(batch, token, signal)); }
            catch { /* Missing entries display as unknown. */ }
          }, signal);
        }
        if (!signal.aborted) setHealth(next);
      }
      await Promise.all([loadAlerts, loadHealth()]);
    }, polling);
    return () => { stop(); stopStream(); };
  }, [ids, token, isAdmin, polling]);
  const byNode = useMemo(() => {
    const groups = new Map<string, Alert[]>();
    for (const alert of alerts) {
      if (!alert.sourceNodeId) continue;
      const group = groups.get(alert.sourceNodeId);
      if (group) group.push(alert);
      else groups.set(alert.sourceNodeId, [alert]);
    }
    return groups;
  }, [alerts]);
  return Object.fromEntries(nodes.map(node => [node.id, nodeIndicator(node, health[node.id] ?? undefined, byNode.get(node.id) ?? [], t, alertsReady && (!isAdmin || node.id in health))]));
}
