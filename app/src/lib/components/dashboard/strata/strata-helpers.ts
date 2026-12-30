import { formatPercent, stateLabel, tr } from "#lib/i18n.svelte.js";
import {
  meterTone,
  nodeStatusSummary,
  type NodeView,
} from "#lib/dashboard/homelab-model.js";
import type {
  DeviceEntry,
  PeopleEntry,
  PersonEntry,
  SectionState,
} from "#lib/dashboard/people.js";
import {
  DAY_MS,
  type StatusFacts,
  type Timeline,
} from "#lib/dashboard/strata.js";

export type StatKey = "servers" | "services" | "devices" | "alerts";

export interface Rollout {
  nodeKey: string;
  label: string;
  progress: number;
}

export interface StrataStats {
  apps: number;
  appsNote: string;
  alerts: number;
  connected: number;
}

export interface GaugeTipState {
  node: NodeView;
  right: number;
  top: number;
}

export interface StatCell {
  key: StatKey;
  value: string;
  label: string;
  note: string;
  href: string;
  lamps: Array<string | undefined>;
}

export interface GaugeRow {
  key: string;
  label: string;
  ring: string;
  meaning: string;
  percent: number | null;
  color: string;
  value: string;
}

export interface BeadFit {
  slots: number;
  shown: number;
  hidden: number;
}

export interface HorizonLayout {
  slots: number;
  shown: number;
  hidden: number;
  at: (index: number) => { x: number; y: number };
  arc: string;
  height: number;
  label: number;
}

export const TONE_VAR: Record<string, string> = {
  ok: "var(--color-success)",
  warn: "var(--color-warning)",
  error: "var(--color-destructive)",
  info: "var(--color-info)",
  off: "var(--color-muted-foreground)",
};

export const EVENT_TONE: Record<string, string> = {
  ok: "var(--color-success)",
  info: "var(--color-info)",
  warn: "var(--color-warning)",
  error: "var(--color-destructive)",
};

// Each bead is 4.25rem wide and centred on its point; the points keep half a
// bead from both ends, so no bead hangs out of its lane at any width.
export const BEAD_PX = 76;

// Devices and people sit on a shallow arc, one slot of 112 px (92 on a
// phone) each; the outer slots keep half a slot from the ends, so no label
// leaves the section. The arc and the entries follow the same curve.
// The arc grows with the height the page leaves it: the ends keep room
// for the two label lines under an avatar, the middle rises at most 40 px.
export const HORIZON_LABELS = 50;

// Events close together on the 24-hour line share one place: only the
// first of them is labelled, the rest keep their dot and tooltip.
export const LABEL_GAP_PCT = 14;

export function ringDashArray(radius: number, value: number | null): string {
  const circumference = 2 * Math.PI * radius;
  return `${((circumference * (value ?? 0)) / 100).toFixed(1)} ${circumference.toFixed(1)}`;
}

/** The same tone the server cards show: the design system's axis table. */
export function nodeTone(node: NodeView): string {
  return (
    TONE_VAR[nodeStatusSummary(node.axes).tone] ??
    "var(--color-muted-foreground)"
  );
}

/** Opens the ring tooltip to the left of the ring, kept inside the window. */
export function computeGaugeTipPosition(
  node: NodeView,
  target: EventTarget | null,
): GaugeTipState | null {
  if (!(target instanceof HTMLElement)) return null;
  const rect = target.getBoundingClientRect();
  const half = 130;
  const middle = rect.top + rect.height / 2;
  return {
    node,
    right: Math.max(8, window.innerWidth - rect.left + 12),
    top: Math.min(Math.max(middle, half + 8), window.innerHeight - half - 8),
  };
}

/** Tooltip rows for the load rings, in ring order, outside in. */
export function gaugeRows(node: NodeView): GaugeRow[] {
  return [
    {
      key: "cpu",
      label: "CPU",
      ring: tr("ui.strataDashboard.outerRing"),
      meaning: tr("ui.strataDashboard.processorLoad"),
      percent: node.cpu,
      color: TONE_VAR[meterTone(node.cpu)] ?? "var(--color-muted-foreground)",
    },
    {
      key: "ram",
      label: tr("ui.stacksIdServersServerId.memory"),
      ring: tr("ui.strataDashboard.middleRing"),
      meaning: tr("ui.strataDashboard.memoryInUse"),
      percent: node.ram,
      color: "var(--color-info)",
    },
    {
      key: "disk",
      label: tr("ui.stacksIdServersServerId.disk"),
      ring: tr("ui.strataDashboard.innerRing"),
      meaning: tr("ui.strataDashboard.storageUsed"),
      percent: node.disk,
      color: TONE_VAR[meterTone(node.disk)] ?? "var(--color-muted-foreground)",
    },
  ].map((row) => ({
    ...row,
    value:
      row.percent === null
        ? tr("ui.time.notReported")
        : formatPercent(row.percent),
  }));
}

export function nodeFacts(node: NodeView): string[] {
  return [...new Set([node.role, node.kit, node.placement].filter(Boolean))];
}

/** How many beads fit the lane; the last slot becomes "+N" when not all do. */
export function beadFit(width: number, count: number): BeadFit {
  const capacity = width > 0 ? Math.max(2, Math.floor(width / BEAD_PX)) : 6;
  const slots = Math.min(count, Math.min(8, capacity));
  const shown = count > slots ? slots - 1 : count;
  return { slots, shown, hidden: count - shown };
}

export function beadLeft(index: number, count: number): string {
  return count <= 1
    ? "2.125rem"
    : `calc(2.125rem + (100% - 4.25rem) * ${(index / (count - 1)).toFixed(4)})`;
}

/** People first, then devices: online ones before the most recently seen. */
export function sortOrbitItems(
  people: SectionState<PersonEntry>,
  devices: SectionState<DeviceEntry>,
): PeopleEntry[] {
  return [
    ...(people.state === "ready" ? people.items : []),
    ...[...(devices.state === "ready" ? devices.items : [])].sort(
      (left, right) =>
        Number(right.online === true) - Number(left.online === true) ||
        (Date.parse(right.lastSeen ?? "") || 0) -
          (Date.parse(left.lastSeen ?? "") || 0),
    ),
  ];
}

export function computeHorizon(
  width: number,
  heightInput: number,
  count: number,
): HorizonLayout {
  // A phone gets narrower slots, so three entries still share the arc.
  const slot = width > 0 && width < 480 ? 92 : 112;
  const pad = slot / 2;
  const height = Math.max(84, heightInput);
  const base = height - HORIZON_LABELS;
  const rise = Math.min(40, base - 18);
  const horizonY = (x: number) =>
    base - Math.sin(Math.PI * Math.min(1, Math.max(0, x / width))) * rise;
  const span = Math.max(0, width - 2 * pad);
  const capacity = width > 0 ? Math.max(1, Math.floor(span / slot) + 1) : 0;
  const slots = Math.min(count, capacity);
  const shown = count > slots ? slots - 1 : count;
  const at = (index: number) => {
    const t = slots <= 1 ? 0.5 : index / (slots - 1);
    const x = pad + span * t;
    return { x, y: horizonY(x) };
  };
  const arc =
    width > 0
      ? "M" +
        Array.from({ length: 41 }, (_, step) => {
          const x = (width * step) / 40;
          return `${x.toFixed(1)},${horizonY(x).toFixed(1)}`;
        }).join(" L")
      : "";
  return {
    slots,
    shown,
    hidden: count - shown,
    at,
    arc,
    height,
    label: slot - 6,
  };
}

export function computeLabelledEvents(
  timeline: Timeline | null,
  now: number,
): Set<string> {
  const labelled = new Set<string>();
  if (!timeline) return labelled;
  let lastPct = -Infinity;
  for (const event of timeline.events.slice(-12)) {
    const pct = ((event.at - (now - DAY_MS)) / DAY_MS) * 100;
    if (pct - lastPct >= LABEL_GAP_PCT) {
      labelled.add(event.id);
      lastPct = pct;
    }
  }
  return labelled;
}

export function collectOrbitMessages(
  people: SectionState<PersonEntry>,
  devices: SectionState<DeviceEntry>,
): string[] {
  return [
    people.state === "unavailable" || people.state === "error"
      ? people.message
      : "",
    devices.state === "unavailable" || devices.state === "error"
      ? devices.message
      : "",
    ...(people.state === "ready" ? (people.notices ?? []) : []),
    ...(devices.state === "ready" ? (devices.notices ?? []) : []),
  ].filter(Boolean);
}

/** One lamp per Node / device: lit when connected or online. */
export function buildStatCells(
  facts: StatusFacts,
  stats: StrataStats,
  nodes: NodeView[],
  devices: SectionState<DeviceEntry>,
): StatCell[] {
  const deviceCount =
    devices.state === "ready" ? String(devices.items.length) : "—";
  const deviceNote =
    devices.state === "ready"
      ? tr("ui.homelab.onlineCount", {
          count: devices.items.filter((item) => item.online).length,
        })
      : devices.state === "loading"
        ? tr("common.loading")
        : stateLabel("unavailable");

  return [
    {
      key: "servers",
      value: String(facts.nodes),
      label: tr("ui.strataDashboard.nodes"),
      note: `${stats.connected}/${facts.nodes} connected`,
      href: "/monitoring",
      lamps: nodes.map(nodeTone),
    },
    {
      key: "services",
      value: String(stats.apps),
      label: tr("ui.services.services"),
      note: stats.appsNote,
      href: "/services",
      lamps: [],
    },
    {
      key: "devices",
      value: deviceCount,
      label: tr("ui.strataDashboard.devices"),
      note: deviceNote,
      href: "#strata-devices",
      lamps:
        devices.state === "ready"
          ? devices.items.map((item) =>
              item.online ? TONE_VAR.ok : TONE_VAR.off,
            )
          : [],
    },
    {
      key: "alerts",
      value: String(stats.alerts),
      label: tr("ui.strataDashboard.alerts"),
      note:
        stats.alerts === 0 ? tr("ui.strata.quiet") : tr("ui.strata.activeNote"),
      href: "/monitoring",
      lamps: [],
    },
  ];
}
