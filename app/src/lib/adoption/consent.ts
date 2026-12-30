import {
  homeChangeRefusalText,
  isCreationAccountChanged,
  parseApiError,
} from "#lib/api/errors.js";
import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
import type { ApplicationAdoptionConsent } from "#lib/api/services.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

/** What the household can take back on its own; the rest always remains. */
export const POWER_RIGHTS: readonly string[] = ["start", "stop", "restart"];

const REASONS: Record<string, MessageKey> = {
  household_decision_required: "ui.services.adoptionConsent.ownSignIn",
  adoption_plan_spent: "ui.services.adoptionDraft.changed",
  adoption_draft_changed: "ui.services.adoptionDraft.changed",
  adoption_consent_changed: "ui.services.adoptionDraft.changed",
  adoption_consent_expired: "ui.services.adoptionConsent.expired",
  adoption_consent_withdrawn: "ui.services.adoptionConsent.withdrawn",
  adoption_consent_used: "ui.services.adoptionConsent.started",
  adoption_withdrawal_unconfirmed:
    "ui.services.adoptionConsent.withdrawalUnconfirmed",
};

const reasonOf = (cause: unknown) =>
  (parseApiError(cause).details as { reason_code?: unknown } | null | undefined)
    ?.reason_code;

/** The server already has the command: only the release leads back. */
export const adoptionStarted = (cause: unknown) =>
  reasonOf(cause) === "adoption_consent_used";

/** What a refused approval, withdrawal or takeover means for the person. */
export function adoptionConsentErrorText(cause: unknown): string {
  // Turned away at the sign-in: nothing ran whose evidence could be reviewed.
  if (isCreationAccountChanged(cause))
    return tr("ui.homeAssistantMove.accountUnverified");
  if (isSessionRenewalPending(cause)) return tr("sessionRenewal.pending");
  const code = reasonOf(cause);
  const reason = typeof code === "string" ? REASONS[code] : undefined;
  return (
    homeChangeRefusalText(cause) ?? tr(reason ?? "ui.services.adoptionFailed")
  );
}

/** Approving ends at the server's time; the rights do not end with it. */
export function consentExpired(
  consent: ApplicationAdoptionConsent | null | undefined,
  now: number,
): boolean {
  return !!consent && !(now <= Date.parse(consent.approve_by));
}
