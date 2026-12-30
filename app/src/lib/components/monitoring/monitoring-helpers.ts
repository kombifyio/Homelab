import type {
  AlertState,
  AvailabilityEpisode,
  AvailabilityReport,
  AvailabilityWindow,
} from "#lib/api/monitoring.js";
import type { CanonicalServer } from "#lib/api/registry.js";
import type { CanonicalService } from "#lib/api/services.js";
import {
  formatDateTime,
  formatNumber,
  formatPercent,
  stateLabel,
  tr,
  trn,
} from "#lib/i18n.svelte.js";

export const REFRESH_INTERVAL_MS = 30_000;

export const AVAILABILITY_WINDOWS = [
  "7d",
  "30d",
  "90d",
] as const satisfies AvailabilityWindow[];

export const MONITORING_HASH_SECTIONS = ["now", "alerts", "history"] as const;

export interface AvailabilityEpisodeRow extends AvailabilityEpisode {
  server_name: string | undefined;
}

/** "30d" as the language writes it: "30 days", "30 Tage", "30天". */
export function windowLabel(
  window: AvailabilityWindow,
  unitDisplay: "narrow" | "long",
): string {
  return formatNumber(Number.parseInt(window, 10), {
    style: "unit",
    unit: window.endsWith("h") ? "hour" : "day",
    unitDisplay,
  });
}

export function buildAvailabilityWindowItems(): {
  value: AvailabilityWindow;
  label: string;
}[] {
  return AVAILABILITY_WINDOWS.map((value) => ({
    value,
    label: windowLabel(value, "narrow"),
  }));
}

export function buildRibbonLegend(): { label: string; fill: string }[] {
  return [
    { label: stateLabel("connected"), fill: "oklch(0.74 0.15 155)" },
    { label: stateLabel("degraded"), fill: "oklch(0.79 0.14 80)" },
    { label: stateLabel("offline"), fill: "oklch(0.67 0.2 25)" },
    { label: tr("ui.monitoring.noData"), fill: "#262c31" },
  ];
}

/** Null ratio means no observed time — never render it as 0 %. */
export function formatRatio(ratio: number | null | undefined): string {
  if (ratio === null || ratio === undefined) return tr("ui.monitoring.noData");
  return formatPercent(ratio * 100, ratio >= 0.9995 ? 0 : 2);
}

export function formatStamp(value: string | undefined): string {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "—";
  return formatDateTime(date, { dateStyle: "short", timeStyle: "short" });
}

export function serviceLabel(count: number): string {
  return trn("ui.inventory.serviceCount", count);
}

export function serverAllowsDetach(
  server: CanonicalServer | undefined,
): boolean {
  return server?.allowed_actions?.includes("detach") === true;
}

/** Share of the largest cause, so the bars compare against a real maximum. */
export function causeShare(
  availability: AvailabilityReport | null,
  seconds: number,
): number {
  const largest = availability?.by_cause[0]?.seconds ?? 0;
  if (largest <= 0) return 4;
  return Math.max(4, Math.round((seconds / largest) * 100));
}

export function buildInventoryById(
  servers: CanonicalServer[],
): Record<string, CanonicalServer> {
  const byId: Record<string, CanonicalServer> = {};
  for (const server of servers) {
    byId[server.id] = server;
  }
  return byId;
}

export function buildServiceCountByServer(
  services: CanonicalService[],
): Record<string, number> {
  const counts: Record<string, number> = {};
  for (const service of services) {
    if (!service.server_id) continue;
    counts[service.server_id] = (counts[service.server_id] ?? 0) + 1;
  }
  return counts;
}

/** Nodes whose connection axis is not currently carrying service. */
export function countOfflineServers(servers: CanonicalServer[]): number {
  return servers.filter((server) => {
    const state = server.connection?.state ?? "";
    return state === "offline" || state === "revoked" || state === "stale";
  }).length;
}

/** Episodes across the fleet, worst-first: ongoing before closed. */
export function sortAvailabilityEpisodes(
  availability: AvailabilityReport | null,
): AvailabilityEpisodeRow[] {
  const rows = (availability?.servers ?? []).flatMap((server) =>
    server.episodes.map((episode) => ({
      ...episode,
      server_name: episode.server_name || server.name,
    })),
  );
  return rows.sort((a, b) => {
    if (a.ongoing !== b.ongoing) return a.ongoing ? -1 : 1;
    return new Date(b.started_at).getTime() - new Date(a.started_at).getTime();
  });
}

/** The server an alert is about, from its rule labels or expression. */
export function findAlertServer(
  alert: AlertState,
  inventoryById: Record<string, CanonicalServer>,
): CanonicalServer | undefined {
  const id =
    alert.rule.labels?.node_id ??
    alert.rule.labels?.server_id ??
    /node_id="([^"]+)"/.exec(alert.rule.expr)?.[1];
  return id ? inventoryById[id] : undefined;
}
