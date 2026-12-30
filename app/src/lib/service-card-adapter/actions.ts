import type { ServiceCardAction } from "@kombiverselabs/ui/service";
import type { RegistryManagementState } from "#lib/api/registry.js";
import { tr } from "#lib/i18n.svelte.js";

/** Ownership as the UI may reason about it. `unknown` is a real answer. */
type ServiceManagementState = RegistryManagementState | "unknown";

/** Managed-service actions the governed endpoint executes today. */
export type GovernedServiceAction =
  | "start"
  | "stop"
  | "restart"
  | "logs"
  | "freeze"
  | "unfreeze"
  | "update";

const GOVERNED_ACTIONS: readonly GovernedServiceAction[] = [
  "logs",
  "start",
  "stop",
  "restart",
  "update",
  "freeze",
  "unfreeze",
];
/**
 * Actions the owner guardrail suppresses. `freeze`/`unfreeze` are excluded on
 * purpose: they change the guardrail rather than the runtime, and the backend
 * never offers both at once.
 */
const MUTATING_ACTIONS: ReadonlySet<GovernedServiceAction> = new Set([
  "start",
  "stop",
  "restart",
  "update",
]);
/** Guardrail changes are owner decisions, so they carry the approval gate. */
const APPROVAL_ACTIONS: ReadonlySet<GovernedServiceAction> = new Set([
  "start",
  "stop",
  "restart",
  "update",
  "freeze",
  "unfreeze",
]);

interface ServiceCardActionContext {
  /** The backend capability grant (`ServiceRuntime.allowed_actions`). */
  allowedActions: readonly string[];
  /**
   * Resolved ownership dimension. Kept for callers that still gate on it; the
   * lock slot now comes from `allowedActions`, which is the backend's own
   * answer to whether this service can be locked.
   */
  managementState: ServiceManagementState;
  /**
   * The persisted owner guardrail (`mutation_lock`). While locked the backend
   * drops the mutating actions from `allowed_actions`; the card still renders
   * them, disabled with this reason, so a familiar button never just vanishes.
   */
  locked?: boolean;
  /** Why the service is locked, e.g. "Locked by alex · 2h ago". */
  lockedReason?: string;
  /**
   * Actions this installation cannot send to its servers. They stay visible,
   * disabled with this reason.
   */
  withheld?: { actions: readonly GovernedServiceAction[]; reason: string };
  /** The governed action currently in flight for this service, if any. */
  activeAction?: string;
  /** True while the post-mutation StackKits verify pass is running. */
  converging?: boolean;
  /** Runs a governed action (owner approval handled by the caller). */
  onAction: (action: GovernedServiceAction) => void;
  /**
   * "Stack it": adopt an observed service into a stack. Rendered only when the
   * backend granted `adopt` and the caller can open the adoption flow.
   */
  onAdopt?: () => void;
  /**
   * Why "Stack it" is withheld from an Unstacked service. When set and the
   * backend did not grant `adopt`, the card keeps the action, disabled with
   * this reason, so compact and expanded cards explain the denial instead of
   * silently dropping the offer.
   */
  adoptDeniedReason?: string;
  /**
   * An update is known for this service. A locked service then still shows
   * the Update action, disabled with the lock reason, so the strip never
   * offers something that silently vanished.
   */
  updateAvailable?: boolean;
  /** Opens the service UI; omitted when no safe address exists. */
  onOpen?: () => void;
  /** Opens the service detail sheet. */
  onDetails?: () => void;
}

/**
 * Build the capability-driven card action array: a button exists only for a
 * backend-granted action, mutations announce the owner-approval gate, and an
 * in-flight job renders on its own button (executing → verifying) while the
 * sibling mutations lock with an honest reason.
 */
export function serviceCardActions(
  context: ServiceCardActionContext,
): ServiceCardAction[] {
  const granted = GOVERNED_ACTIONS.filter((action) =>
    context.allowedActions.includes(action),
  );
  const busy = Boolean(context.activeAction);
  const actions: ServiceCardAction[] = granted.map((action) => {
    const isActive = context.activeAction === action;
    const state = isActive
      ? context.converging
        ? "verifying"
        : "executing"
      : busy && MUTATING_ACTIONS.has(action)
        ? "disabled"
        : APPROVAL_ACTIONS.has(action)
          ? "needs_approval"
          : "ready";
    return {
      id: action,
      state,
      disabledReason:
        state === "disabled"
          ? tr("ui.serviceCardAdapter.anotherGovernedActionIsRunning")
          : undefined,
      onSelect: () => context.onAction(action),
    };
  });
  // A locked service has no mutating actions granted, so the buttons an owner
  // is used to would silently disappear. Render them disabled with the lock
  // reason instead: the API contract stays narrow, the surface stays honest.
  if (context.locked) {
    for (const action of MUTATING_ACTIONS) {
      if (granted.includes(action)) continue;
      if (action === "update" && !context.updateAvailable) continue;
      actions.push({
        id: action,
        state: "disabled",
        disabledReason:
          context.lockedReason ?? tr("ui.serviceCardAdapter.locked"),
        onSelect: () => {},
      });
    }
  }
  if (!context.locked && context.withheld) {
    for (const action of context.withheld.actions) {
      if (granted.includes(action)) continue;
      actions.push({
        id: action,
        state: "disabled",
        disabledReason: context.withheld.reason,
        onSelect: () => {},
      });
    }
  }
  if (context.onAdopt && context.allowedActions.includes("adopt")) {
    actions.push({ id: "adopt", state: "ready", onSelect: context.onAdopt });
  } else if (context.adoptDeniedReason) {
    actions.push({
      id: "adopt",
      state: "disabled",
      disabledReason: context.adoptDeniedReason,
      onSelect: () => {},
    });
  }
  if (context.onDetails) {
    actions.push({ id: "details", onSelect: context.onDetails });
  }
  if (context.onOpen) {
    actions.push({ id: "open", onSelect: context.onOpen });
  }
  return actions;
}

/**
 * Whether the owner guardrail is engaged. An absent lock is unlocked: a
 * backend that predates the field has no guardrail, and reading its silence as
 * "locked" would freeze every service on an older deployment.
 */
export function serviceIsLocked(lock?: { state?: string }): boolean {
  return (lock?.state ?? "unlocked").trim().toLowerCase() === "locked";
}

/**
 * Human explanation of a lock, for the disabled-action tooltip and the detail
 * sheet chip. Falls back to the bare fact rather than inventing an actor.
 */
export function serviceLockReason(lock?: {
  state?: string;
  actor?: string;
  changed_at?: string;
}): string | undefined {
  if (!serviceIsLocked(lock)) return undefined;
  const actor = lock?.actor?.trim();
  return actor
    ? tr("ui.serviceCardAdapter.lockedBy", { actor })
    : tr("ui.serviceCardAdapter.locked");
}
