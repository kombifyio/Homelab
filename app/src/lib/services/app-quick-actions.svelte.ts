/**
 * Quick actions on an application card (owner direction 2026-10-10).
 *
 * Cards, the "…" menu and the application detail sheet read one action list,
 * built by `applicationActions` (application-actions.ts): restart and back up
 * sit on a stacked card, everything else in the menu, and an action the
 * control plane does not grant stays listed, disabled with its reason.
 *
 * The provider lives in context so a page creates one tracker and every card
 * on it, Node cards included, renders the same executing truth. The sheet
 * reads the same tracker for logs and activity.
 */
import { getContext, setContext } from "svelte";
import type { CanonicalService } from "../api/services";
import { tr } from "../i18n.svelte";
import {
  applicationActions,
  servicesHref,
  type AppAction,
} from "./application-actions";
import { applicationReading } from "./application-reading";
import { ServiceActionTracker } from "./service-action-tracker.svelte";

export type AppCardAction = AppAction;
export { servicesHref };

const CONTEXT_KEY = Symbol("app-quick-actions");

export interface AppQuickActions {
  /** The card and menu actions of an application (Open is the card itself). */
  actionsFor: (members: readonly CanonicalService[]) => AppAction[];
  /** The full list, Open included, for the detail sheet. */
  sheetActionsFor: (members: readonly CanonicalService[]) => AppAction[];
  readonly tracker: ServiceActionTracker;
  /** The last failure, cleared on the next action. */
  readonly error: string | null;
}

export function createAppQuickActions(options: {
  refresh: () => Promise<void>;
  services: () => readonly CanonicalService[];
}) {
  const tracker = new ServiceActionTracker({
    refresh: options.refresh,
    reading: (serviceId) => applicationReading(options.services(), serviceId),
  });
  let error = $state<string | null>(null);

  function build(members: readonly CanonicalService[]): AppAction[] {
    return applicationActions({
      members,
      tracker,
      handlers: {
        onResult: (failure) => (error = failure),
        onCopyFailed: () => (error = tr("ui.nodeRow.copyFailed")),
      },
    });
  }

  /** Starts the job loop; returns the cleanup for onMount. */
  function start(): () => void {
    tracker.start();
    const interval = setInterval(() => {
      if (tracker.hasActiveJobs() || tracker.hasConverging()) {
        void tracker.tick();
      }
    }, 3000);
    return () => {
      clearInterval(interval);
      tracker.stop();
    };
  }

  const provider: AppQuickActions = {
    actionsFor: (members) => build(members).filter((action) => action.id !== "open"),
    sheetActionsFor: build,
    tracker,
    get error() {
      return error;
    },
  };
  setContext(CONTEXT_KEY, provider);
  return { provider, start };
}

/** The page's quick-action provider, or undefined where none is set. */
export function appQuickActions(): AppQuickActions | undefined {
  return getContext<AppQuickActions | undefined>(CONTEXT_KEY);
}
