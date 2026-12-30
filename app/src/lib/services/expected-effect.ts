/** The words for the effect that proves an adopted Home Assistant works. */
import { homeChangeRefusalText, parseApiError } from "#lib/api/errors.js";
import type {
  ExpectedEffectTarget,
  ExpectedEffectValue,
} from "#lib/api/services.js";
import {
  formatNumber,
  formatPercent,
  tr,
  type MessageKey,
} from "#lib/i18n.svelte.js";

const STATES: Record<string, MessageKey> = {
  on: "ui.expectedEffect.state.on",
  off: "ui.expectedEffect.state.off",
  open: "ui.expectedEffect.state.open",
  closed: "ui.expectedEffect.state.closed",
  heat: "ui.expectedEffect.state.heat",
  cool: "ui.expectedEffect.state.cool",
  heat_cool: "ui.expectedEffect.state.heatCool",
  auto: "ui.expectedEffect.state.auto",
  dry: "ui.expectedEffect.state.dry",
  fan_only: "ui.expectedEffect.state.fanOnly",
};

const REASONS: Record<string, MessageKey> = {
  read_only_connection_unavailable: "ui.expectedEffect.reason.noConnection",
  home_assistant_unreachable: "ui.expectedEffect.reason.unreachable",
  home_assistant_starting: "ui.expectedEffect.reason.unreachable",
  home_assistant_auth_refused: "ui.expectedEffect.reason.refused",
  home_assistant_version_missing: "ui.expectedEffect.reason.versionMissing",
  home_assistant_version_unsupported:
    "ui.expectedEffect.reason.versionUnsupported",
  home_assistant_recovery_mode: "ui.expectedEffect.reason.recovery",
  home_assistant_safe_mode: "ui.expectedEffect.reason.safeMode",
  home_assistant_no_expected_effect: "ui.adoptedIncident.step.nameEffect",
  home_assistant_clock_differs: "ui.expectedEffect.reason.clock",
  home_assistant_effect_start_recorded:
    "ui.expectedEffect.reason.startRecorded",
  home_assistant_expected_entity_missing: "ui.expectedEffect.reason.missing",
  home_assistant_expected_automation_inactive:
    "ui.expectedEffect.reason.inactive",
  home_assistant_no_effect_since_failure: "ui.expectedEffect.reason.noEffect",
  home_assistant_effect_not_attributable:
    "ui.expectedEffect.reason.notAttributable",
  home_assistant_effect_differs: "ui.expectedEffect.reason.differs",
  home_assistant_confirm_again: "ui.expectedEffect.reason.confirmAgain",
  home_assistant_read_paused: "ui.expectedEffect.reason.paused",
  home_assistant_answer_unproven: "ui.expectedEffect.reason.unproven",
  home_assistant_update_in_progress: "ui.expectedEffect.reason.updateInProgress",
  home_assistant_version_mismatch: "ui.expectedEffect.reason.versionMismatch",
  post_update_verification_missing: "ui.expectedEffect.reason.postUpdateMissing",
  home_assistant_instance_changed: "ui.expectedEffect.reason.instanceChanged",
  home_assistant_identity_unproven: "ui.expectedEffect.reason.identityUnproven",
  expected_effect_changed: "ui.expectedEffect.reason.changed",
  expected_effect_unknown: "ui.expectedEffect.reason.inactive",
  adoption_consent_missing: "ui.adoptedIncident.step.reviewConsent",
  household_decision_required: "ui.services.adoptionConsent.ownSignIn",
};

/** Why nothing was proven; an unknown reason is said to be unreadable. */
export function effectReasonText(code: string): string {
  return tr(REASONS[code] ?? "ui.adoptedIncident.checkUnreadable");
}

export function effectErrorText(cause: unknown): string {
  const parsed = parseApiError(cause);
  const code = (parsed.details as { reason_code?: unknown } | null)
    ?.reason_code;
  return (
    homeChangeRefusalText(cause) ??
    (typeof code === "string" && REASONS[code]
      ? tr(REASONS[code])
      : parsed.message)
  );
}

function valueText({ kind, amount }: ExpectedEffectValue): string {
  switch (kind) {
    case "brightness":
      // Home Assistant counts brightness from 1 to 255.
      return tr("ui.expectedEffect.value.brightness", {
        value: formatPercent((amount / 255) * 100),
      });
    case "percentage":
      return tr("ui.expectedEffect.value.percentage", {
        value: formatPercent(amount),
      });
    case "current_position":
      return tr("ui.expectedEffect.value.position", {
        value: formatPercent(amount),
      });
    case "temperature":
      return tr("ui.expectedEffect.value.temperature", {
        value: `${formatNumber(amount)}°`,
      });
    default:
      return `${kind} ${formatNumber(amount)}`;
  }
}

export function effectText(target: ExpectedEffectTarget): string {
  const state = STATES[target.state];
  return tr("ui.expectedEffect.sentence", {
    trigger: target.trigger.name,
    automation: target.automation.name,
    device: target.device.name,
    result: [
      state ? tr(state) : target.state,
      ...(target.value ? [valueText(target.value)] : []),
    ].join(", "),
  });
}
