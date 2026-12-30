import type {
  ServicePlacement,
  ServiceStatusKind,
} from "@kombiverselabs/ui/service";
import { parsePlacementClass } from "#lib/api/services.js";
import { stateLabel, tr } from "#lib/i18n.svelte.js";

export type HomelabServiceCardSource = {
  id?: string;
  name?: string;
  display_name?: string;
  type?: string;
  status?: string;
  health_reason_code?: string;
  url?: string;
  port?: number | string;
  target_server?: string;
  target_server_id?: string;
  node_name?: string;
  node_id?: string;
  server_name?: string;
  server_id?: string;
  /**
   * Optional because this adapter also renders sources that have no
   * ownership dimension at all (the monitoring cockpit's
   * `StackOperationService`). A missing value is NOT "observed" and NOT
   * "not managed".
   */
  management_state?: string;
  /**
   * An explicit placement supplied by a canonical read model.  Prefer this to
   * inferring a location from a service name: a service on a Cloud VPS is
   * still Cloud even when its Docker/container name looks local.
   */
  placement?: ServicePlacement;
  /**
   * The backend's own placement answer (`local|cloud|managed|unknown`). It is
   * consulted first; `unknown` falls through to the heuristics below.
   */
  placement_class?: string;
  provider?: string;
  /**
   * A real, persisted workflow indicator.  A lifecycle word in `status`
   * alone is not enough to show a migration animation.
   */
  operation_state?: string;
  migration_status?: string;
};

export function serviceCardName(service: HomelabServiceCardSource): string {
  return service.display_name || service.name || tr("ui.services.service");
}

function serviceTypeLabel(service: HomelabServiceCardSource): string {
  return (service.type || "service").replace(/[-_]/g, " ");
}

function serviceTargetLabel(
  service: HomelabServiceCardSource,
): string | undefined {
  return (
    service.target_server ||
    service.node_name ||
    service.server_name ||
    service.target_server_id ||
    service.node_id ||
    service.server_id
  );
}

export function serviceCardMeta(service: HomelabServiceCardSource): string {
  const parts = [serviceTypeLabel(service)];
  const target = serviceTargetLabel(service);
  if (target) parts.push(target);
  if (service.port) parts.push(`:${service.port}`);
  return parts.join(" · ");
}

export function serviceCardPlacement(
  service: HomelabServiceCardSource,
  hint?: string,
): ServicePlacement {
  const measured = parsePlacementClass(service.placement_class);
  if (measured && measured !== "unknown") return measured;
  if (
    service.placement === "cloud" ||
    service.placement === "local" ||
    service.placement === "managed" ||
    service.placement === "serverless" ||
    service.placement === "unknown"
  ) {
    return service.placement;
  }
  const text = [
    service.type,
    service.target_server,
    service.node_name,
    service.server_name,
    service.provider,
    hint,
  ]
    .filter(Boolean)
    .join(" ")
    .toLowerCase();

  if (text.includes("serverless")) return "serverless";
  if (
    text.includes("cloud") ||
    text.includes("managed") ||
    text.includes("lease") ||
    text.includes("runtime")
  ) {
    return "cloud";
  }
  // Provider names are a much safer fallback than a service/container name.
  // Hostinger is intentionally listed here: its VPS instances are Cloud
  // targets even though the services discovered on them are Docker-local.
  if (
    [
      "hostinger",
      "ionos",
      "centron",
      "hetzner",
      "digitalocean",
      "aws",
      "azure",
      "gcp",
      "google cloud",
      "vultr",
      "linode",
    ].some((provider) => text.includes(provider))
  ) {
    return "cloud";
  }
  if (
    text.includes("local") ||
    text.includes("device") ||
    text.includes("homelab")
  ) {
    return "local";
  }
  return "unknown";
}

/**
 * A migration badge must represent an actual operation, not a stale generic
 * status string.  Registry/operations callers may provide either of the two
 * persisted operation fields while older payloads simply render their normal
 * observed health.
 */
export function serviceHasActiveMigration(
  service: HomelabServiceCardSource,
): boolean {
  const operationState = (service.operation_state || "").trim().toLowerCase();
  if (
    [
      "queued",
      "running",
      "waiting",
      "deploying",
      "migrating",
      "pending_verification",
    ].includes(operationState)
  ) {
    return true;
  }
  // migration_status is a projection/status label, not an operation receipt.
  // It can survive an unavailable executor or a partial refresh, so it must
  // never create a migration animation by itself. The explicit operation
  // state above is populated only when a real job is being tracked.
  return false;
}

export function serviceCardStatus(
  service: HomelabServiceCardSource,
): ServiceStatusKind {
  const state = (service.status || "").toLowerCase();
  // Ownership and runtime health are independent dimensions.  An observed
  // service is neither frozen nor migrating merely because it is unmanaged.
  if (state === "archived") return "frozen";
  if (serviceHasActiveMigration(service)) return "migrating";
  if (state.includes("update")) return "update";
  if (
    state === "error" ||
    state === "failed" ||
    state === "degraded" ||
    state === "unhealthy"
  ) {
    return "error";
  }
  if (state === "stopped" || state === "offline") return "stopped";
  if (["starting", "pending", "adopting"].includes(state)) return "pending";
  if (state === "" || state === "unknown") return "unknown";
  return "running";
}

export function serviceCardStatusMessage(
  service: HomelabServiceCardSource,
): string | undefined {
  if (service.status === "archived") {
    return tr("ui.serviceCardAdapter.archivedSourceService");
  }
  if (
    service.status === "error" ||
    service.status === "failed" ||
    service.status === "unhealthy"
  ) {
    return tr("ui.serviceCardAdapter.serviceReportedAnError");
  }
  if (service.status === "starting") {
    return tr("ui.serviceCardAdapter.waitingForADockerHealth");
  }
  if (service.status === "unknown") {
    return tr("ui.serviceCardAdapter.noCurrentRuntimeObservationIs");
  }
  if (service.status === "reachable") {
    return tr("ui.serviceCardAdapter.endpointIsReachableButProtected");
  }
  if (service.health_reason_code === "health_not_measured") {
    return tr("ui.serviceCardAdapter.healthNotMeasured");
  }
  if (service.status === "pending") {
    return tr("ui.serviceCardAdapter.waitingForPlacement");
  }
  if ((service.management_state ?? "").trim().toLowerCase() === "observed") {
    return tr("ui.serviceCardAdapter.observedOnlyAdoptToManage");
  }
  return undefined;
}

const UNMEASURED_HEALTH_STATES = new Set(["", "unknown", "not-required"]);

/**
 * Plain health word for one service component. Never calls an unmeasured
 * running service healthy or starting: when health is absent on a running
 * component it says "not measured".
 */
export function serviceHealthLabel(
  health?: { state?: string; reason_code?: string } | null,
  observedState?: string,
): string {
  const state = (health?.state ?? "").trim().toLowerCase();
  if (!UNMEASURED_HEALTH_STATES.has(state)) {
    return stateLabel(state);
  }
  const observed = (observedState ?? "").trim().toLowerCase();
  if (health?.reason_code === "health_not_measured" || observed === "running") {
    return stateLabel("not_measured");
  }
  return stateLabel(state || "unknown");
}
