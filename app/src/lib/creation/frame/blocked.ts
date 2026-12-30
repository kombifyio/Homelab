import type { ManagedCreationPause } from "#lib/api/stacks.js";
import { tr } from "#lib/i18n.svelte.js";
import { managedProviders } from "#lib/wizard/managed-providers.js";
import type { WizardIssue } from "#lib/wizard/validation-context.js";
import { isProviderUnavailable } from "../creation-pause.svelte";
import {
  creationStepIssues,
  type CreationFacts,
  type CreationStepKey,
} from "../core/index";

/** What stands in the way on the current step, blockers first. */
export function stepIssuesValue(
  current: CreationStepKey,
  facts: CreationFacts,
): WizardIssue[] {
  return creationStepIssues(current, facts).map((issue) => ({
    field: issue.field,
    message: issue.text ?? (issue.messageKey ? tr(issue.messageKey) : ""),
  }));
}

export interface BlockedReasonHost {
  readonly nav: { readonly current: string };
  readonly lastStep: string;
  readonly canDeploy: boolean;
  readonly canGoNext: boolean;
  readonly earlierStepIncomplete: boolean;
  readonly creationPause: ManagedCreationPause | null;
  readonly stepIssues: readonly WizardIssue[];
}

/** Accessible description of the blocked forward control. */
export function blockedReasonValue(
  host: BlockedReasonHost,
  placeClosed: boolean,
): string {
  const onLast = host.nav.current === host.lastStep;
  if (onLast ? host.canDeploy : host.canGoNext) return "";
  if (onLast && host.earlierStepIncomplete) return tr("wizard.stepper.locked");
  const pause = host.creationPause;
  if (onLast && pause && pause.state !== "ready")
    return tr("wizard.server.managed.pause.blocked", {
      provider:
        managedProviders.find((item) => item.value === pause.provider_id)
          ?.label ?? pause.provider_id,
    });
  if (onLast && isProviderUnavailable(pause)) {
    const providerLabel =
      managedProviders.find((item) => item.value === pause!.provider_id)
        ?.label ?? pause!.provider_id;
    const reason = pause!.provider_availability?.reason_code;
    if (reason === "managed_runtime_create_disabled") {
      return tr("wizard.server.managed.capacity.globalDisabledBlocked");
    }
    return tr(
      reason === "provider_capacity_exhausted"
        ? "wizard.server.managed.capacity.blocked"
        : "wizard.server.managed.capacity.disabledBlocked",
      { provider: providerLabel },
    );
  }
  if (onLast && !host.stepIssues.length && placeClosed)
    return tr("wizard.server.managed.locations.closed");
  return host.stepIssues[0]?.message ?? tr("wizard.validation.stepIncomplete");
}
