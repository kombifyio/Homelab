import type { CanonicalService } from "../api/services";

/** What an application's containers and its address say together. */
export type ApplicationState =
  | "broken"
  | "stopped"
  | "starting"
  /** Its containers are fine, its address does not answer. */
  | "unanswered"
  | "running"
  /** Stopped, and nothing says that it should run all the time. */
  | "ended"
  | "unknown";

export interface ApplicationReading {
  /** The row this was read from; every read of the inventory makes a new one. */
  service: CanonicalService;
  state: ApplicationState;
}

export function componentState(component: CanonicalService): ApplicationState {
  const measured = [component.health?.state, component.observed_state].map(
    (value) => (value ?? "").trim().toLowerCase(),
  );
  const says = (...states: string[]) =>
    measured.some((value) => states.includes(value));
  if (says("unhealthy", "failed", "error")) {
    switch (component.health?.reason_code) {
      case "address_not_answering":
        return "unanswered";
      case "container_starting":
        return "starting";
      default:
        return "broken";
    }
  }
  if (says("starting")) return "starting";
  if (says("healthy", "running")) return "running";
  if (says("stopped")) {
    return component.lifecycle === "daemon" &&
      component.operational_impact !== "unknown"
      ? "stopped"
      : "ended";
  }
  return "unknown";
}

// The first of these that any part is in speaks for an application that was
// just started: every part that should run has to, and a container that is
// still coming up explains an address that does not answer.
const DECIDING_FIRST: readonly ApplicationState[] = [
  "broken",
  "stopped",
  "starting",
  "unanswered",
  "running",
  "ended",
];

/**
 * One service in the newest inventory, with the state of the application it
 * belongs to: a container can run while the application's address, a component
 * of its own, does not answer yet.
 */
export function applicationReading(
  services: readonly CanonicalService[],
  serviceId: string,
): ApplicationReading | undefined {
  const service = services.find((candidate) => candidate.id === serviceId);
  if (!service) return undefined;
  const states = services
    .filter(
      (candidate) =>
        candidate.id === service.id ||
        (Boolean(service.application_key) &&
          // The shared group of everything that belongs to no application.
          service.application_key !== "system" &&
          candidate.application_key === service.application_key &&
          candidate.kit_deployment_id === service.kit_deployment_id &&
          candidate.server_id === service.server_id &&
          !candidate.provenance?.superseded_by),
    )
    .filter((candidate) => candidate.lifecycle !== "one_shot")
    // A container the home's plan does not name says nothing about a part that
    // the plan does name.
    .filter(
      (candidate) =>
        service.operational_impact === "unknown" ||
        candidate.operational_impact !== "unknown",
    )
    .map(componentState);
  return {
    service,
    state: DECIDING_FIRST.find((state) => states.includes(state)) ?? "unknown",
  };
}
