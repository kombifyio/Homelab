import type {
  ManagedServiceAction,
  ApplicationVersionOffer,
  CanonicalService,
} from "../../api/services";
import { confirmInApp } from "../../dialogs/in-app-dialog";
import { homeChangeStopped } from "../../support/plan";
import { tr } from "../../i18n.svelte";
import type { GovernedServiceAction } from "../../service-card-adapter";
import { runOwnApplicationPower, runOwnApplicationUpdate } from "../own-application";
import {
  componentGrants,
  primaryComponent,
  applicationVersion,
  updateTarget,
} from "../application-card";
import type { ServiceActionTracker } from "../service-action-tracker.svelte";
import {
  actionLabel,
  applicationActionTargets,
  type ApplicationAction,
  type ApplicationFacts,
} from "./state";
import {
  confirmApplicationAction,
  confirmApplicationUpdate,
  confirmLockChange,
  defaultApplicationUpdateOffer,
  homeUpdateStopped,
  isApplicationUpdate,
} from "./approvals";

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

export type MemberRun = ApplicationAction | "backup" | "restore" | "lock" | "unlock";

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
