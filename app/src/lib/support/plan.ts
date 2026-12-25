import { CLOUD_SETUP_GOALS } from "#lib/wizard/builder-goals.js";
import type { GoalsConfig } from "#lib/wizard/types.js";
import { cloudHref } from "#lib/cloud-links.js";
import { get } from "svelte/store";
import type { HomeChangesRefusal } from "#lib/api/features.js";
import type { ParsedApiError } from "#lib/api/errors.js";
import { HOME_CHANGE_TEXT, homeChangeRefusalOf } from "#lib/api/errors.js";
import { renewGatewayTokenForAccountChange } from "#lib/auth/gateway-auth.js";
import { tr } from "#lib/i18n.svelte.js";
import { confirmInApp, noticeInApp } from "#lib/dialogs/in-app-dialog.js";
import { homeChangesRefused, loadFeatures } from "#lib/stores/features.js";
import { MANAGED_SETUP_CONTINUATION } from "#lib/server-links.js";

/**
 * The plan page in Cloud, where a plan-less account chooses a plan. Every app
 * feature is in every paid plan, so the step names a plan, never a feature.
 */
export function planHref(): string {
  return cloudHref("/dashboard/billing");
}

/** The short hint beside a change of a running homelab this account cannot make. */
export function homeChangeText(reason: HomeChangesRefusal): string {
  return tr(HOME_CHANGE_TEXT[reason]);
}

/**
 * Asks for the rights again after the person was on the plan page: the token
 * they came with still names the plan before it.
 */
export async function rereadPlan(): Promise<void> {
  await renewGatewayTokenForAccountChange();
  await loadFeatures(true);
}

/**
 * For an action without a page or dialog of its own: says in its place why this
 * account cannot make the change, with the way to the plans. True when it did,
 * so that the action does not start.
 */
export async function homeChangeStopped(title: string): Promise<boolean> {
  const reason = get(homeChangesRefused);
  if (!reason) return false;
  const message = homeChangeText(reason);
  if (reason === "owner_decides") {
    await noticeInApp({ title, message });
  } else if (
    await confirmInApp({
      title,
      message,
      confirmText: tr("maintenance.choosePlan"),
    })
  ) {
    window.open(planHref(), "_blank", "noopener");
    window.addEventListener("focus", () => void rereadPlan(), { once: true });
  }
  return true;
}

/** What an ErrorCallout shows for a change refused for one of these reasons. */
export function homeChangeRefusal(parsed: ParsedApiError): {
  message: string;
  action: { href: string; label: string; beside: true } | null;
} | null {
  const reason = homeChangeRefusalOf(parsed);
  if (!reason) return null;
  return {
    message: homeChangeText(reason),
    action:
      reason === "plan_required"
        ? {
            href: planHref(),
            label: tr("maintenance.choosePlan"),
            beside: true,
          }
        : null,
  };
}

/**
 * The plan page for a managed server. Cloud sends a completed checkout of a
 * plan that includes one back to `/setup` with the continuation, which opens
 * the creation on that server; any other plan stays on Cloud.
 */
export function managedPlanHref(goals?: GoalsConfig): string {
  const params = new URLSearchParams({
    continue_intent: MANAGED_SETUP_CONTINUATION,
  });
  const selected = CLOUD_SETUP_GOALS.filter((goal) => goals?.[goal]);
  if (selected.length) params.set("managed_goals", selected.join(","));
  return cloudHref(`/dashboard/billing?${params}`);
}
