import type { Component } from "svelte";
import type { CanonicalService, ServiceApplication } from "../../api/services";
import { isMessageKey, tr } from "../../i18n.svelte";
import { serviceIsLocked, serviceLockReason } from "../../service-card-adapter";
import {
  type FANOUT_ACTIONS,
  componentsGranting,
  updateTarget,
} from "../application-card";
import { isDatabaseMove } from "../database-move";
import {
  actionFailed,
  isActionActive,
  type ServiceActionTracker,
  type TrackedServiceAction,
} from "../service-action-tracker.svelte";

export type ApplicationAction = (typeof FANOUT_ACTIONS)[number] | "update";

/** What an application-level action reads of an application. */
export type ApplicationFacts = Pick<
  ServiceApplication,
  "display_name" | "components" | "version"
>;

/** Services an application-level action would run on right now, each once. */
export function applicationActionTargets(
  application: Pick<ServiceApplication, "components" | "version">,
  action: ApplicationAction,
): CanonicalService[] {
  if (action === "update") {
    const target = updateTarget(application);
    return target ? [target] : [];
  }
  return oncePerService(componentsGranting(application, action));
}

/**
 * Components of one declared application share the service that starts, stops
 * and restarts all of them, so one action on it covers them. A second one waits
 * behind the first on the server until its permission has run out.
 */
function oncePerService(components: CanonicalService[]): CanonicalService[] {
  const targets = new Map<string, CanonicalService>();
  for (const component of components) {
    const control = component.provenance?.declared_control_service_key;
    const shared = typeof control === "string" && control !== "";
    const key = [
      component.kit_deployment_id,
      component.server_id,
      shared ? control : component.service_key,
    ].join("\n");
    if (!shared || !targets.has(key)) targets.set(key, component);
  }
  return [...targets.values()];
}

/** One line about what an application's last action did. */
export interface ApplicationActionLine {
  componentId: string;
  name: string;
  job: TrackedServiceAction;
}

/**
 * What the last actions of an application's components came to. An application
 * restarts as a whole, so components with the same result share one line under
 * the application's name. A failure the page already states (`shown`) and a
 * collected log page add no line.
 */
export function applicationActionLines(
  application: Pick<ServiceApplication, "display_name" | "components">,
  tracker: ServiceActionTracker,
  shown: string | null,
): ApplicationActionLine[] {
  const lines = new Map<string, ApplicationActionLine>();
  for (const component of application.components) {
    const job = tracker.jobs[component.id];
    if (!job) continue;
    const failed = actionFailed(job);
    if (failed ? job.detail === shown : job.action === "logs") continue;
    const result = [
      job.action,
      job.state,
      job.converging ?? false,
      job.reasonCode ?? "",
      job.applicationOutcome?.result ?? "",
      job.detail ?? "",
    ].join("\n");
    const line = lines.get(result);
    if (line) line.name = application.display_name;
    else {
      lines.set(result, { componentId: component.id, name: component.name, job });
    }
  }
  return [...lines.values()];
}

export function actionLabel(action: string): string {
  const key = `ui.services.action.${action}`;
  return isMessageKey(key) ? tr(key) : action;
}

/**
 * The backend's explanation for a withheld adoption, by reason code. A source
 * without an exact container identity cannot be bound; otherwise the connected
 * Guard lacks a capable published StackKits release (or the backend predates
 * the assessment), which the general message covers.
 */
export function adoptionUnavailableReason(
  adoption?: CanonicalService["adoption"],
): string {
  // Only an application without a standard is stacked as an own application;
  // then its own reason decides, otherwise the reason of its route.
  switch (adoption?.stack_it?.reason_code ?? adoption?.reason_code) {
    case "application_source_identity_unavailable":
      return tr("ui.services.adoptionSourceIdentityUnavailable");
    case "application_stacked":
      return tr("ui.services.stacked");
    case "adoption_profile_missing":
    case "adoption_profile_not_executable":
      return tr("ui.services.adoptionProfileMissing");
    case "application_part_of_known":
      return tr("ui.services.adoptionPartOfKnown");
    case "application_adoption_unavailable":
    case "application_stack_unavailable":
      return tr("ui.services.adoptionReleaseUnavailable");
    default:
      return tr("ui.services.adoptionUnavailable");
  }
}

/**
 * Why "Stack it" is withheld from an Unstacked (observed) component, or
 * undefined when it is granted or does not apply. The owner lock wins: the
 * backend withholds `adopt` from a locked service even when the source could
 * be adopted.
 */
export function adoptionDeniedReason(
  component: Pick<
    CanonicalService,
    "management_state" | "allowed_actions" | "mutation_lock" | "adoption"
  >,
): string | undefined {
  if (component.management_state !== "observed") return undefined;
  if (component.allowed_actions.includes("adopt")) return undefined;
  if (serviceIsLocked(component.mutation_lock)) {
    return serviceLockReason(component.mutation_lock);
  }
  return adoptionUnavailableReason(component.adoption);
}

/**
 * The action in flight on any component. A database move runs under its own
 * row, so it holds back the application's actions without showing as its Update.
 */
export function runningAction(
  components: readonly CanonicalService[],
  tracker: ServiceActionTracker,
): { action: string; converging?: boolean } | undefined {
  for (const component of components) {
    const job = tracker.jobs[component.id];
    if (!job || !isActionActive(job)) continue;
    return {
      action: isDatabaseMove(component, job) ? "database_move" : job.action,
      converging: job.converging,
    };
  }
  return undefined;
}

function measured(component: CanonicalService): string {
  return (
    [component.health?.state, component.observed_state]
      .map((value) => (value || "").trim().toLowerCase())
      .find((value) => value !== "" && value !== "unknown") ?? ""
  );
}

/** Whether the application is running (any member reports it so). */
export function applicationRunning(
  members: readonly CanonicalService[],
): boolean {
  return members.some((member) =>
    ["healthy", "running", "reachable"].includes(measured(member)),
  );
}

/* ------------------------------------------------------------------------ *
 * The one action list of an application.
 *
 * Cards, the "…" menu and the detail sheet read the same array, so an
 * application offers the same actions on every screen. An action the control
 * plane does not grant stays in the list, disabled with its plain reason.
 * ------------------------------------------------------------------------ */

export type AppActionId =
  | "open"
  | "restart"
  | "start"
  | "stop"
  | "update"
  | "terminal"
  | "logs"
  | "backup"
  | "restore"
  | "lock"
  | "unlock"
  | "move"
  | "add"
  | "takeout"
  | "copy"
  | "remove";

export type AppActionState =
  | "ready"
  | "needs_approval"
  | "executing"
  | "verifying"
  | "disabled";

export interface AppAction {
  id: AppActionId;
  label: string;
  icon: Component;
  state: AppActionState;
  disabledReason?: string;
  href?: string;
  external?: boolean;
  onSelect?: () => void | Promise<void>;
  destructive?: boolean;
  /** Shown on the card itself; otherwise it lives in the "…" menu. */
  direct?: boolean;
  /** A management action of a stacked application. */
  managed?: boolean;
  /** An action of this list is running right now. */
  busy?: boolean;
}

export interface AppActionHandlers {
  /** Result of a governed run: a failure message, or null. */
  onResult?: (failure: string | null) => void;
  onCopyFailed?: () => void;
  /** Services page: opens the terminal; its reason refuses it. */
  terminal?: { reason?: string; onSelect?: () => void };
  move?: { reason?: string; onSelect?: () => void };
  remove?: { reason?: string; onSelect?: () => void; href?: string };
  add?: { onSelect?: () => void };
  takeOut?: { onSelect?: () => void };
}
