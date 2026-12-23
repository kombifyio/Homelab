import { CLOUD_SETUP_GOALS } from "#lib/wizard/builder-goals.js";
import type { GoalsConfig } from "#lib/wizard/types.js";
import { cloudHref } from "#lib/cloud-links.js";
import { MANAGED_SETUP_CONTINUATION } from "#lib/server-links.js";

/**
 * The plan page in Cloud, where a plan-less account chooses a plan. Every app
 * feature is in every paid plan, so the step names a plan, never a feature.
 */
export function planHref(): string {
  return cloudHref("/dashboard/billing");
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
