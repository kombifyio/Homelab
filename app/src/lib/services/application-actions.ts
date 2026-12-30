/**
 * Governed application actions: one owner approval, then the action runs on
 * every component that grants it. Shared by the Services board and the
 * application detail page so both gate and report identically.
 */
import type { ServiceCardAction } from "@kombiverselabs/ui/service";
import type {
  CanonicalService,
  ServiceApplication,
  ServiceVersionInfo,
} from "../api/services";
import {
  serviceCardActions,
  serviceIsLocked,
  serviceLockReason,
  serviceOpenUrl,
  updatesItself,
  type GovernedServiceAction,
} from "../service-card-adapter";
import { applicationEntryUrl } from "../dashboard/homelab-model";
import {
  grantedActions,
  adoptTarget,
  applicationLocked,
  applicationVersion,
  componentsGranting,
  isDatabaseUpdate,
  logsTarget,
  updateTarget,
} from "./application-card";
import {
  commandChannelUnsupported,
  serviceActionFailureText,
} from "./service-action-failure";
import { isActionActive, type ServiceActionTracker } from "./service-action-tracker.svelte";
import {
  adoptionDeniedReason,
  runningAction,
  type ApplicationAction,
} from "./application-actions/state";

export {
  actionLabel,
  adoptionDeniedReason,
  adoptionUnavailableReason,
  applicationActionLines,
  applicationRunning,
  type AppAction,
  type AppActionHandlers,
  type AppActionId,
  type AppActionState,
  type ApplicationAction,
  type ApplicationActionLine,
  type ApplicationFacts,
} from "./application-actions/state";
export {
  runApplicationAction,
  runApplicationVersionUpdate,
  runComponentAction,
} from "./application-actions/execution";
export { applicationActions, servicesHref } from "./application-actions/menu";

export interface ApplicationCardHandlers {
  /** Open the logs of one component (sheet or tab). */
  onLogs: (target: CanonicalService) => void;
  /** Run an approved application-level action. */
  onRun: (action: ApplicationAction) => void;
  /** Open the adoption flow for the observed component. */
  onAdopt: (target: CanonicalService) => void;
  /** Open the application URL. */
  onOpen: (url: string) => void;
  /** Open the application detail page; omitted on the page itself. */
  onDetails?: () => void;
}

/**
 * The capability-driven action array of an application card. Each action is
 * offered only when a component can execute it: start/stop/restart fan out to
 * every component that grants them behind one approval, update runs on the
 * primary component, Stack it adopts the observed component, logs open on the
 * primary component. In-flight jobs of any component render on their button.
 * An update nobody has to start has no button here; the application's own menu
 * and version list still start one early.
 */
export function applicationCardActions(
  application: ServiceApplication,
  tracker: ServiceActionTracker,
  handlers: ApplicationCardHandlers,
): ServiceCardAction[] {
  const granted = new Set<string>();
  for (const action of ["logs", "start", "stop", "restart"] as const) {
    if (componentsGranting(application, action).length > 0) {
      granted.add(action);
    }
  }
  if (
    updateTarget(application) &&
    !updatesItself(applicationVersion(application))
  ) {
    granted.add("update");
  }
  const adoptable = adoptTarget(application);
  if (adoptable) granted.add("adopt");
  const unstacked = application.components.find(
    (component) => component.management_state === "observed",
  );
  const running = runningAction(application.components, tracker);
  const lockedComponent = application.components.find((component) =>
    serviceIsLocked(component.mutation_lock),
  );
  const openUrl = applicationEntryUrl(
    application.components,
    serviceOpenUrl(application.access),
  );
  return serviceCardActions({
    allowedActions: [...granted],
    managementState: "unknown",
    locked: applicationLocked(application),
    lockedReason: serviceLockReason(lockedComponent?.mutation_lock),
    withheld: withheldByChannel(application.components),
    activeAction: running?.action,
    converging: running?.converging,
    updateAvailable:
      stackUpdateAvailable(applicationVersion(application)) ||
      application.components.some((component) =>
        component.own_application?.actions.includes("update"),
      ),
    onAction: (action: GovernedServiceAction) => {
      if (action === "logs") {
        const target = logsTarget(application);
        if (target) handlers.onLogs(target);
        return;
      }
      if (
        action === "start" ||
        action === "stop" ||
        action === "restart" ||
        action === "update"
      ) {
        handlers.onRun(action);
      }
    },
    onAdopt: adoptable ? () => handlers.onAdopt(adoptable) : undefined,
    adoptDeniedReason:
      !adoptable && unstacked ? adoptionDeniedReason(unstacked) : undefined,
    onOpen: openUrl ? () => handlers.onOpen(openUrl) : undefined,
    onDetails: handlers.onDetails,
  });
}

export interface ComponentCardHandlers {
  onAction: (action: GovernedServiceAction) => void;
  onAdopt: () => void;
  onOpen?: () => void;
  onDetails?: () => void;
}

/** The capability-driven action array of one component (one runtime row). */
export function componentCardActions(
  component: CanonicalService,
  tracker: ServiceActionTracker,
  handlers: ComponentCardHandlers,
): ServiceCardAction[] {
  const job = tracker.jobs[component.id];
  const active = isActionActive(job);
  return serviceCardActions({
    allowedActions: grantedActions(component).filter(
      (action) =>
        action !== "update" ||
        (!isDatabaseUpdate(component.version) &&
          !updatesItself(component.version)),
    ),
    managementState: component.management_state,
    locked: serviceIsLocked(component.mutation_lock),
    lockedReason: serviceLockReason(component.mutation_lock),
    withheld: withheldByChannel([component]),
    activeAction: active ? runningAction([component], tracker)?.action : undefined,
    converging: job?.converging,
    updateAvailable:
      stackUpdateAvailable(component.version) ||
      Boolean(component.own_application?.actions.includes("update")),
    onAction: handlers.onAction,
    onAdopt: handlers.onAdopt,
    adoptDeniedReason: adoptionDeniedReason(component),
    onOpen: handlers.onOpen,
    onDetails: handlers.onDetails,
  });
}

/** The actions the connection to the servers cannot carry, with the reason. */
function withheldByChannel(
  components: readonly CanonicalService[],
): { actions: GovernedServiceAction[]; reason: string } | undefined {
  const affected = components.filter(commandChannelUnsupported);
  if (affected.length === 0) return undefined;
  const actions: GovernedServiceAction[] = ["start", "stop", "restart"];
  if (
    affected.some(
      ({ version }) =>
        version?.update_available && version.update_mode === "stackkit_upgrade",
    )
  ) {
    actions.push("update");
  }
  return { actions, reason: serviceActionFailureText("channelUnsupported") };
}

/**
 * An executable update: a pending StackKits release (the stack) or an
 * application update (this application only). A bundled version arrives with
 * a StackKits release and has no own action.
 */
function stackUpdateAvailable(version?: ServiceVersionInfo | null): boolean {
  return Boolean(
    version?.update_available &&
      (version.update_mode === "stackkit_upgrade" ||
        version.update_mode === "application_update"),
  );
}
