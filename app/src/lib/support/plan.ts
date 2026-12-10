import { cloudHref } from "#lib/cloud-links.js";

/**
 * The plan page in Cloud, where a plan-less account chooses a plan. Every app
 * feature is in every paid plan, so the step names a plan, never a feature.
 */
export function planHref(): string {
  return cloudHref("/dashboard/billing");
}
