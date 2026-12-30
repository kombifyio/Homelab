import type {
  ApplicationUpdateSelection,
  ApplicationVersionOffer,
  CanonicalService,
  ServiceApplication,
  ServiceVersionInfo,
} from "../../api/services";
import { confirmInApp } from "../../dialogs/in-app-dialog";
import { homeChangeStopped } from "../../support/plan";
import { homeChangesRefused } from "../../stores/features";
import { getCanonicalServer } from "../../api/registry";
import { getStackKitsUpdate } from "../../api/guard";
import { get } from "svelte/store";
import { tr } from "../../i18n.svelte";
import { advisorySeverityLabel, recommendationText } from "../../service-card-adapter";
import { applicationVersion } from "../application-card";
import { actionLabel, type ApplicationAction } from "./state";

/**
 * Whether an update of the home is stopped for want of a plan, after saying so.
 * One that brings a security fix for this server needs none; when that cannot be
 * read, the server decides.
 */
export async function homeUpdateStopped(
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

export async function confirmApplicationAction(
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
