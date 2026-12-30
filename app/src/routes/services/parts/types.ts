import type { JobDetail } from "#lib/api/jobs.js";
import type {
  RegistryService,
  ServiceRegistryPayload,
} from "#lib/api/registry.js";
import type { ServerAccess } from "#lib/api/server-access.js";
import type { CanonicalService } from "#lib/api/services.js";
import type { MessageKey } from "#lib/i18n.svelte.js";
import type { PlacementColumn } from "#lib/services/placement.js";
import type {
  ServiceCardAction,
  ServiceCardActions,
  ServiceMetric,
  ServicePlacement,
  ServiceStatusKind,
  ServiceUpdate,
} from "@kombiverselabs/ui/service";

/** Structurally compatible with `ServiceListItem` from `ServiceList.svelte`. */
export interface ServicesListItem extends ServiceCardActions {
  id: string;
  name: string;
  meta: string;
  actions?: ServiceCardAction[];
  desiredState?: string;
  observedState?: string;
  description?: string;
  address?: string;
  addressUnavailableReason?: string;
  detailsHref?: string;
  placement: ServicePlacement;
  status: ServiceStatusKind;
  statusLabel?: string;
  statusMessage?: string;
  managementLabel?: string;
  metrics?: ServiceMetric[];
  runtimeTargetId: string;
  freshnessLabel?: string;
  sourceLabel?: string;
  workflowLabel?: string;
  targetLabel?: string;
  targetKind?: string;
  logoDomain?: string;
  logoSrc?: string;
  version?: string;
  update?: ServiceUpdate;
  updateClass?: string;
  locked?: boolean;
  lockedReason?: string;
  attention?: boolean;
}

/** Structurally compatible with `ServiceListGroup` from `ServiceList.svelte`. */
export interface ServicesListGroup {
  id: string;
  name: string;
  meta?: string;
  targetKind?: string;
  items: ServicesListItem[];
}

export const emptyRegistry: ServiceRegistryPayload = {
  catalog: [],
  kit_deployments: [],
  servers: [],
  services: [],
};

// Views, deep-linked as `?tab=`: all services (default), the placement
// board (`servers`) and the installed use cases (`use-cases`).
export type ServicesTab = "services" | "servers" | "use-cases";

export const SERVICES_TABS: readonly ServicesTab[] = [
  "services",
  "servers",
  "use-cases",
];

export function servicesTabFrom(value: string | null): ServicesTab {
  return SERVICES_TABS.includes(value as ServicesTab)
    ? (value as ServicesTab)
    : "services";
}

export interface StackItModalState {
  service: CanonicalService;
  mode: "stack" | "restore_original" | "release_original";
}

export interface ContainerTerminalState {
  serverId: string;
  serverName: string;
  container: string;
}

export type ServerAccessEntry = ServerAccess | "loading" | "error";

// Native moves started on the Placement Board, keyed by source StackKit
// and workload. The card presentation is bound to the accepted job; a
// generic service status alone never turns a card into "moving".
export interface BoardMove {
  stackId: string;
  jobId: string;
  serviceIds: string[];
  job?: JobDetail;
  statusUnavailable: boolean;
}

export interface RuntimeServiceRow extends ServicesListItem {
  details: string;
  runtime: CanonicalService;
  /** Where the service opens, when it has a reachable http(s) address. */
  accessUrl?: string;
  registry?: RegistryService;
  runtimeTargetName: string;
}

export interface ApplicationSummary {
  total: number;
  running: number;
  pending: number;
  observed: number;
  error: number;
}

export interface PlacementClassCard {
  key: string;
  name: string;
  meta: string;
  serviceId: string | undefined;
  status: ServiceStatusKind;
  statusLabel: string | undefined;
  native: boolean;
  managedServiceSlots: 0 | null;
}

export interface PlacementClassViewData {
  native: PlacementClassCard[];
  managed: PlacementClassCard[];
  columns: PlacementColumn[];
}

export const PLACEMENT_KEYS: Record<ServicePlacement, MessageKey> = {
  cloud: "ui.services.placement.cloud",
  local: "ui.services.placement.local",
  managed: "ui.services.placement.managed",
  serverless: "ui.services.placement.managed",
  unknown: "ui.services.placement.unknown",
};

export const RUNNING_STATES = ["healthy", "running", "reachable"];
export const PENDING_STATES = ["pending", "unknown", "adopting", "starting"];
export const ERROR_STATES = [
  "degraded",
  "error",
  "failed",
  "unhealthy",
  "offline",
];
