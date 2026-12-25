/**
 * Governed application actions: one owner approval, then the action runs on
 * every component that grants it. Shared by the Services board and the
 * application detail page so both gate and report identically.
 */
import type { ServiceCardAction } from "@kombiverselabs/ui/service";
import type { Component } from "svelte";
import {
  Archive,
  ArchiveRestore,
  ArrowRightLeft,
  CircleArrowUp,
  Copy,
  ExternalLink,
  Layers,
  Lock,
  LockOpen,
  LogOut,
  Play,
  RotateCw,
  ScrollText,
  Square,
  SquareTerminal,
  Trash2,
} from "@lucide/svelte";
import type {
  ApplicationUpdateSelection,
  ManagedServiceAction,
  ApplicationVersionOffer,
  CanonicalService,
  ServiceApplication,
  ServiceVersionInfo,
} from "../api/services";
import { confirmInApp } from "../dialogs/in-app-dialog";
import { homeChangeStopped } from "../support/plan";
import { homeChangesRefused } from "../stores/features";
import { getCanonicalServer } from "../api/registry";
import { getStackKitsUpdate } from "../api/guard";
import { get } from "svelte/store";
import { isMessageKey, tr } from "../i18n.svelte";
import {
  advisorySeverityLabel,
  recommendationText,
  serviceCardActions,
  serviceIsLocked,
  serviceLockReason,
  serviceOpenUrl,
  type GovernedServiceAction,
} from "../service-card-adapter";
import {
  runOwnApplicationPower,
  runOwnApplicationUpdate,
} from "./own-application";
import {
  applicationEntryUrl,
  applicationOpenUrl,
} from "../dashboard/homelab-model";
import { containerTerminalTarget } from "./application-access";
import { terminalFactText } from "../components/server-access/terminal-facts";
import {
  FANOUT_ACTIONS,
  grantedActions,
  componentGrants,
  primaryComponent,
  adoptTarget,
  applicationLocked,
  applicationVersion,
  componentsGranting,
  isDatabaseUpdate,
  logsTarget,
  updateTarget,
} from "./application-card";
import { isDatabaseMove } from "./database-move";
import {
  actionFailed,
  isActionActive,
  type ServiceActionTracker,
  type TrackedServiceAction,
} from "./service-action-tracker.svelte";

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
 * Whether an update of the home is stopped for want of a plan, after saying so.
 * One that brings a security fix for this server needs none; when that cannot be
 * read, the server decides.
 */
async function homeUpdateStopped(
  component: Pick<CanonicalService, "server_id"> | undefined,
  title: string,
): Promise<boolean> {
  if (get(homeChangesRefused) === "plan_required") {
    try {
      const server = await getCanonicalServer(component?.server_id ?? "");
      const update = await getStackKitsUpdate(server.worker_id ?? "");
      if (update.without_plan) return false;
    } catch {
      return false;
    }
  }
  return homeChangeStopped(title);
}

async function confirmApplicationAction(
  application: Pick<
    ServiceApplication,
    "display_name" | "components" | "version"
  >,
  action: ApplicationAction,
  targetCount: number,
): Promise<boolean> {
  const name = application.display_name;
  const label = actionLabel(action);
  if (action === "update") {
    const version = applicationVersion(application);
    return confirmInApp({
      title: tr("ui.services.actionTitle", { action: label, name }),
      message: tr("ui.serviceCards.confirmUpdate", {
        name,
        from: version?.current || tr("ui.serviceCards.versionUnknown"),
        to: version?.latest || tr("ui.serviceCards.versionUnknown"),
      }),
      confirmText: tr("ui.serviceCards.approveUpdate"),
      tone: "primary",
    });
  }
  return confirmInApp({
    title: tr("ui.services.actionTitle", { action: label, name }),
    message:
      targetCount > 1
        ? tr("ui.serviceCards.confirmFanout", {
            action: label.toLowerCase(),
            name,
            count: targetCount,
          })
        : tr("ui.services.confirmGoverned", {
            action: label.toLowerCase(),
            name,
          }),
    confirmText: tr("ui.services.approveAction", {
      action: label.toLowerCase(),
    }),
    tone: action === "stop" ? "warning" : "primary",
  });
}

/** The update fact moves one application, not the whole stack. */
export function isApplicationUpdate(
  version: ServiceVersionInfo | undefined,
): boolean {
  return version?.update_mode === "application_update";
}

/**
 * The release an application update offers by default: the security fix in
 * every setting, else the version the fact offers.
 */
export function defaultApplicationUpdateOffer(
  version: ServiceVersionInfo | undefined,
): ApplicationVersionOffer | undefined {
  if (!version) return undefined;
  if (version.security_fix?.digest) return version.security_fix;
  return version.newer_versions?.find(
    (offer) => offer.version === version.latest && offer.digest,
  );
}

/**
 * Owner decision for one application update. A checked version is one plain
 * approval; an unchecked one is updated only on the owner's own
 * responsibility; a security fix names the advisory and its severity. Returns
 * the selection to send, or null when declined.
 */
export async function confirmApplicationUpdate(
  application: Pick<
    ServiceApplication,
    "display_name" | "components" | "version"
  >,
  offer: ApplicationVersionOffer,
): Promise<ApplicationUpdateSelection | null> {
  const version = applicationVersion(application);
  if (!offer.digest || !version) return null;
  const name = application.display_name;
  const from = version.current || tr("ui.serviceCards.versionUnknown");
  const title = tr("ui.serviceCards.updateTitle", { name });
  const fix =
    version.security_fix?.version === offer.version
      ? version.security_fix
      : undefined;
  // The version that fixes a known vulnerability needs no plan.
  if (!fix && (await homeChangeStopped(title))) return null;
  const advisory = fix
    ? version.advisories?.find(
        (entry) =>
          fix.advisories.includes(entry.id) && entry.affects === "installed",
      )
    : undefined;
  const selection: ApplicationUpdateSelection = {
    version: offer.version,
    digest: offer.digest,
  };
  if (advisory) selection.advisory_id = advisory.id;
  if (!offer.tested) selection.acknowledge_untested = true;
  // Two short lines: the move with its one qualifier, and the safety net.
  const notes: string[] = [];
  if (advisory) {
    notes.push(
      tr("ui.serviceCards.appUpdate.fixes", {
        advisory: advisory.id,
        severity: advisorySeverityLabel(advisory.severity),
      }),
    );
  }
  const opinion = advisory
    ? undefined
    : recommendationText(offer.recommendation);
  if (opinion) notes.push(opinion);
  if (!offer.tested) notes.push(tr("ui.serviceCards.update.unchecked"));
  const message = `${tr("ui.serviceCards.appUpdate.line", {
    from,
    to: offer.version,
    note: notes.join(" · "),
  })}\n${tr("ui.serviceCards.appUpdate.safety")}`;
  const approved = await confirmInApp({
    title,
    message,
    confirmText: offer.tested
      ? tr("ui.serviceCards.approveUpdate")
      : tr("ui.serviceCards.approveUnchecked"),
    tone: advisory
      ? "danger"
      : offer.recommendation?.verdict === "recommended"
        ? "primary"
        : "warning",
  });
  return approved ? selection : null;
}

/**
 * Update one application to a chosen release (the default offer, or a newer
 * version the owner picked behind "Show newer versions"). Returns a failure
 * message, or null when nothing failed (including a declined approval).
 */
export async function runApplicationVersionUpdate(
  tracker: ServiceActionTracker,
  application: ApplicationFacts,
  offer: ApplicationVersionOffer,
): Promise<string | null> {
  const target = updateTarget(application);
  if (!target) return null;
  const selection = await confirmApplicationUpdate(application, offer);
  if (!selection) return null;
  return tracker.run(target, "update", undefined, selection);
}

/**
 * Run an application-level action behind one approval. Returns a failure
 * message, or null when nothing failed (including a declined approval).
 */
export async function runApplicationAction(
  tracker: ServiceActionTracker,
  application: ApplicationFacts,
  action: ApplicationAction,
): Promise<string | null> {
  const targets = applicationActionTargets(application, action);
  if (targets.length === 0) return null;
  const own = targets.find((target) => target.own_application);
  if (own) {
    // An app StackKits runs as an own application: its reviewed lifecycle.
    const failure =
      action === "update"
        ? await runOwnApplicationUpdate(own)
        : await runOwnApplicationPower(own, action);
    await tracker.refreshInventory();
    return failure;
  }
  if (action === "update" && isApplicationUpdate(applicationVersion(application))) {
    const offer = defaultApplicationUpdateOffer(applicationVersion(application));
    return offer
      ? runApplicationVersionUpdate(tracker, application, offer)
      : null;
  }
  const title = tr("ui.services.actionTitle", {
    action: actionLabel(action),
    name: application.display_name,
  });
  if (
    action === "update"
      ? await homeUpdateStopped(targets[0], title)
      : await homeChangeStopped(title)
  ) {
    return null;
  }
  if (!(await confirmApplicationAction(application, action, targets.length))) {
    return null;
  }
  const failures = await Promise.all(
    targets.map((target) => tracker.run(target, action)),
  );
  return failures.find((failure) => failure !== null) ?? null;
}

/** Owner decision about the guardrail of one component; returns whether it was approved. */
export async function confirmLockChange(
  component: Pick<CanonicalService, "name">,
  action: "freeze" | "unfreeze",
): Promise<boolean> {
  const label = actionLabel(action);
  return confirmInApp({
    title: tr("ui.services.actionTitle", {
      action: label,
      name: component.name,
    }),
    message:
      action === "freeze"
        ? tr("ui.services.confirmLock", { name: component.name })
        : tr("ui.services.confirmUnlock", { name: component.name }),
    confirmText: tr("ui.services.approveAction", {
      action: label.toLowerCase(),
    }),
    tone: action === "freeze" ? "warning" : "primary",
  });
}

/**
 * Run one governed action on a single component behind its own owner approval
 * (guardrail changes get their own wording). Logs need no approval. Returns a
 * failure message, or null when nothing failed (including a declined approval).
 */
export async function runComponentAction(
  tracker: ServiceActionTracker,
  component: CanonicalService,
  action: GovernedServiceAction,
): Promise<string | null> {
  if (action === "freeze" || action === "unfreeze") {
    if (!(await confirmLockChange(component, action))) return null;
    return tracker.run(component, action);
  }
  if (component.own_application && action !== "logs") {
    if (action === "update" || action === "start" || action === "stop" || action === "restart") {
      const failure =
        action === "update"
          ? await runOwnApplicationUpdate(component)
          : await runOwnApplicationPower(component, action);
      await tracker.refreshInventory();
      return failure;
    }
  }
  if (action === "update" && isApplicationUpdate(component.version ?? undefined)) {
    const offer = defaultApplicationUpdateOffer(component.version ?? undefined);
    if (!offer) return null;
    const selection = await confirmApplicationUpdate(
      { display_name: component.name, components: [component], version: component.version },
      offer,
    );
    return selection ? tracker.run(component, "update", undefined, selection) : null;
  }
  if (action !== "logs") {
    const label = actionLabel(action);
    const title = tr("ui.services.actionTitle", {
      action: label,
      name: component.name,
    });
    if (action === "update" && (await homeUpdateStopped(component, title)))
      return null;
    if (
      (action === "start" || action === "stop" || action === "restart") &&
      (await homeChangeStopped(title))
    )
      return null;
    const approved = await confirmInApp({
      title,
      message: tr("ui.services.confirmGoverned", {
        action: label.toLowerCase(),
        name: component.name,
      }),
      confirmText: tr("ui.services.approveAction", {
        action: label.toLowerCase(),
      }),
      tone: action === "stop" ? "warning" : "primary",
    });
    if (!approved) return null;
  }
  return tracker.run(component, action);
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
  // An unmanaged container is stacked as an own application: its own reason
  // decides; Home Assistant keeps the in-place profile's reason.
  switch (adoption?.stack_it?.reason_code ?? adoption?.reason_code) {
    case "application_source_identity_unavailable":
      return tr("ui.services.adoptionSourceIdentityUnavailable");
    case "application_stacked":
      return tr("ui.services.stacked");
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
function runningAction(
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
  if (updateTarget(application)) granted.add("update");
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
      (action) => action !== "update" || !isDatabaseUpdate(component.version),
    ),
    managementState: component.management_state,
    locked: serviceIsLocked(component.mutation_lock),
    lockedReason: serviceLockReason(component.mutation_lock),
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

/** Deep link to the Services page, which hosts the dialogs of some actions. */
export function servicesHref(serviceId: string, extra = ""): string {
  return `/services?service=${encodeURIComponent(serviceId)}${extra}`;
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

type MemberRun = ApplicationAction | "backup" | "restore" | "lock" | "unlock";

/** Owner approval, then the action on every member that grants it. */
export async function runMembersAction(
  tracker: ServiceActionTracker,
  name: string,
  members: readonly CanonicalService[],
  action: MemberRun,
): Promise<string | null> {
  const facts: ApplicationFacts = {
    display_name: name,
    components: [...members],
    version: primaryComponent({ components: [...members], version: null })
      ?.version,
  };
  if (action === "backup" || action === "restore") {
    const target = members.find((member) => componentGrants(member, action));
    if (!target) return null;
    const label =
      action === "backup" ? tr("ui.nodeRow.backupNow") : tr("ui.appSheet.restore");
    const approved = await confirmInApp({
      title: tr("ui.services.actionTitle", { action: label, name }),
      message: tr("ui.services.confirmGoverned", {
        action: label.toLowerCase(),
        name,
      }),
      confirmText: tr("ui.services.approveAction", {
        action: label.toLowerCase(),
      }),
      tone: "primary",
    });
    if (!approved) return null;
    // Restore is prepared in the list; the governed endpoint names it the
    // same way as the other actions once the backend grants it.
    return tracker.run(target, action as ManagedServiceAction);
  }
  if (action === "lock" || action === "unlock") {
    const verb = action === "lock" ? "freeze" : "unfreeze";
    const targets = members.filter((member) => componentGrants(member, verb));
    if (targets.length === 0) return null;
    if (!(await confirmLockChange({ name }, verb))) return null;
    const failures = await Promise.all(
      targets.map((target) => tracker.run(target, verb)),
    );
    return failures.find((failure) => failure !== null) ?? null;
  }
  return runApplicationAction(tracker, facts, action);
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

export function applicationActions(input: {
  members: readonly CanonicalService[];
  tracker: ServiceActionTracker;
  handlers?: AppActionHandlers;
}): AppAction[] {
  const { members, tracker } = input;
  const handlers = input.handlers ?? {};
  const lead = members[0];
  if (!lead) return [];
  const name =
    lead.application_display_name?.trim() || lead.name || lead.service_key;
  const facts: ApplicationFacts = {
    display_name: name,
    components: [...members],
    version: primaryComponent({ components: [...members], version: null })
      ?.version,
  };
  const stacked = members.some((member) => member.management_state === "managed");
  const locked = members.some((member) => serviceIsLocked(member.mutation_lock));
  const lockedMember = members.find((member) =>
    serviceIsLocked(member.mutation_lock),
  );
  const running = runningAction(members, tracker);
  const isRunning = applicationRunning(members);
  const url = applicationEntryUrl(members, applicationOpenUrl(members));
  const unavailable: string = locked
    ? (serviceLockReason(lockedMember?.mutation_lock) ??
      tr("ui.appSheet.reason.unavailable"))
    : !stacked
      ? tr("ui.appSheet.reason.addFirst")
      : tr("ui.appSheet.reason.unavailable");

  function governed(
    id: AppActionId,
    granted: boolean,
    reason: string,
    jobAction: string = id,
  ): Pick<AppAction, "state" | "disabledReason" | "busy"> {
    if (!granted) return { state: "disabled", disabledReason: reason };
    if (running) {
      if (running.action === jobAction) {
        return {
          state: running.converging ? "verifying" : "executing",
          busy: true,
        };
      }
      return {
        state: "disabled",
        disabledReason: tr("ui.serviceCardAdapter.anotherGovernedActionIsRunning"),
      };
    }
    return { state: "needs_approval" };
  }

  const run = (action: MemberRun) => async () => {
    handlers.onResult?.(await runMembersAction(tracker, name, members, action));
  };
  const fanoutGranted = (action: ApplicationAction) =>
    applicationActionTargets(facts, action).length > 0;
  const hasUpdateFact = members.some(
    (member) =>
      (member.version?.update_available && !isDatabaseUpdate(member.version)) ||
      member.own_application?.actions.includes("update"),
  );

  const actions: AppAction[] = [];
  const push = (action: AppAction) => actions.push(action);

  push(
    url
      ? { id: "open", label: tr("ui.services.open"), icon: ExternalLink, state: "ready", href: url, external: true }
      : { id: "open", label: tr("ui.services.open"), icon: ExternalLink, state: "disabled", disabledReason: tr("ui.appSheet.reason.noAddress") },
  );

  const power = (
    id: "restart" | "start" | "stop",
    icon: Component,
    reason: string,
    direct: boolean,
  ) => {
    const granted = fanoutGranted(id);
    const next = governed(id, granted, reason);
    push({
      id,
      label: actionLabel(id),
      icon,
      ...next,
      managed: stacked,
      direct: direct && stacked && next.state !== "disabled",
      onSelect: granted ? run(id) : undefined,
    });
  };
  power("restart", RotateCw, unavailable, true);
  power("start", Play, isRunning && !locked && stacked ? tr("ui.appSheet.reason.alreadyRunning") : unavailable, false);
  power("stop", Square, !isRunning && !locked && stacked ? tr("ui.appSheet.reason.alreadyStopped") : unavailable, false);

  const updateGranted = fanoutGranted("update");
  push({
    id: "update",
    label: tr("ui.nodeRow.update"),
    icon: CircleArrowUp,
    ...governed(
      "update",
      updateGranted,
      hasUpdateFact || locked ? unavailable : tr("ui.appSheet.reason.noUpdate"),
    ),
    managed: stacked,
    onSelect: updateGranted ? run("update") : undefined,
  });

  // Terminal: the host knows the server's access; without it a link to the
  // Services page, which checks it before it opens.
  const terminalMember = members.find((member) => containerTerminalTarget(member));
  const fact = terminalMember?.terminal;
  const terminalReason =
    handlers.terminal?.reason ??
    (!terminalMember
      ? stacked
        ? tr("ui.appSheet.reason.notRunning")
        : tr("ui.appSheet.reason.addFirst")
      : fact && !fact.available
        ? terminalFactText(fact.reason) ||
          tr("ui.serverAccessActions.terminalAccessIsUnavailable")
        : undefined);
  push({
    id: "terminal",
    label: tr("ui.serverAccessActions.openTerminal"),
    icon: SquareTerminal,
    state: terminalReason ? "disabled" : "ready",
    disabledReason: terminalReason,
    onSelect: terminalReason ? undefined : handlers.terminal?.onSelect,
    href:
      terminalReason || handlers.terminal?.onSelect || !terminalMember
        ? undefined
        : servicesHref(terminalMember.id, "&terminal=1"),
  });

  const logsMember = logsTarget(facts);
  push({
    id: "logs",
    label: tr("ui.nodeRow.appLogs", { app: name }),
    icon: ScrollText,
    state: logsMember ? "ready" : "disabled",
    disabledReason: logsMember ? undefined : tr("ui.appSheet.reason.noLogs"),
    href: logsMember ? servicesHref(logsMember.id, "&sheet=logs") : undefined,
  });

  const recovery = (id: "backup" | "restore", icon: Component, reason: string) => {
    const granted = members.some((member) => componentGrants(member, id));
    push({
      id,
      label: id === "backup" ? tr("ui.nodeRow.backupNow") : tr("ui.appSheet.restore"),
      icon,
      ...governed(id, granted, locked ? unavailable : reason),
      managed: stacked,
      direct: id === "backup" && stacked && granted && !running,
      onSelect: granted ? run(id) : undefined,
    });
  };
  recovery("backup", Archive, tr("ui.appSheet.reason.backup"));
  recovery("restore", ArchiveRestore, tr("ui.appSheet.reason.restore"));

  const unlockGranted = members.some((member) => componentGrants(member, "unfreeze"));
  const lockGranted = members.some((member) => componentGrants(member, "freeze"));
  const lockId = locked ? "unlock" : "lock";
  push({
    id: lockId,
    label: locked ? tr("ui.appSheet.unlock") : tr("ui.appSheet.lock"),
    icon: locked ? LockOpen : Lock,
    ...governed(
      lockId,
      locked ? unlockGranted : lockGranted,
      stacked ? tr("ui.appSheet.reason.unavailable") : tr("ui.appSheet.reason.addFirst"),
      locked ? "unfreeze" : "freeze",
    ),
    onSelect: (locked ? unlockGranted : lockGranted) ? run(lockId) : undefined,
  });

  push({
    id: "move",
    label: tr("ui.services.moveTo"),
    icon: ArrowRightLeft,
    state: !stacked || handlers.move?.reason ? "disabled" : "ready",
    disabledReason: !stacked ? tr("ui.appSheet.reason.addFirst") : handlers.move?.reason,
    onSelect: handlers.move?.onSelect,
    href: handlers.move?.onSelect ? undefined : servicesHref(lead.id, "&move=1"),
  });

  const adoptable = members.find(
    (member) =>
      member.management_state === "observed" && componentGrants(member, "adopt"),
  );
  const observed = members.find((member) => member.management_state === "observed");
  push({
    id: "add",
    label: tr("ui.services.stackIt"),
    icon: Layers,
    state: adoptable ? "ready" : "disabled",
    disabledReason: adoptable
      ? undefined
      : observed
        ? (adoptionDeniedReason(observed) ?? tr("ui.appSheet.reason.unavailable"))
        : tr("ui.appSheet.reason.alreadyAdded"),
    direct: Boolean(adoptable) || (Boolean(observed) && !stacked),
    onSelect: adoptable ? handlers.add?.onSelect : undefined,
    href: adoptable && !handlers.add?.onSelect ? servicesHref(adoptable.id, "&adopt=1") : undefined,
  });

  const releasable = members.find(
    (member) =>
      member.management_state === "managed" && member.adoption?.release_available,
  );
  push({
    id: "takeout",
    label: tr("ui.services.releaseBinding"),
    icon: LogOut,
    state: releasable ? "ready" : "disabled",
    disabledReason: releasable
      ? undefined
      : stacked
        ? tr("ui.appSheet.reason.takeOut")
        : tr("ui.appSheet.reason.notAdded"),
    onSelect: releasable ? handlers.takeOut?.onSelect : undefined,
    href: releasable && !handlers.takeOut?.onSelect ? servicesHref(releasable.id, "&release=1") : undefined,
  });

  if (url) {
    push({
      id: "copy",
      label: tr("ui.nodeRow.copyAddress", { app: name }),
      icon: Copy,
      state: "ready",
      onSelect: async () => {
        try {
          await navigator.clipboard.writeText(url);
        } catch {
          handlers.onCopyFailed?.();
        }
      },
    });
  }

  push({
    id: "remove",
    label: tr("ui.services.remove"),
    icon: Trash2,
    state: handlers.remove?.reason ? "disabled" : "ready",
    disabledReason: handlers.remove?.reason,
    destructive: true,
    onSelect: handlers.remove?.onSelect,
    href: handlers.remove?.onSelect
      ? undefined
      : (handlers.remove?.href ?? servicesHref(lead.id, "&remove=1")),
  });

  return actions;
}
