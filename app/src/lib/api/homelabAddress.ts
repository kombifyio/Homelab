/**
 * The person's confirmation of a homelab's own kombify.me address.
 *
 * A homelab on a server of one's own enrolls at kombify Me under the person's
 * account. Only the person can confirm that, so the run answers a proof and
 * this client hands it to the kombify API with the person's session. The proof
 * holds no secret, and the answer holds none either: the homelab fetches its
 * key itself.
 */
import {
  ApiRequestError,
  parseApiErrorResponse,
  resolveGatewayBearer,
} from "./client";
import { connectGatewayOrigin } from "./connectDevices";
import {
  fetchWithSessionRenewal,
  SESSION_RENEWAL_PENDING_CODE,
} from "#lib/auth/session-renewal.svelte.js";
import { tr } from "#lib/i18n.svelte.js";

const CONFIRM_TIMEOUT_MS = 20_000;

export interface AddressConfirmation {
  ref: string;
  proof: Record<string, string>;
}

export interface AddressEnrollment {
  /** Missing when kombify Me refused `ref` as given up before. */
  id?: string;
  ref: string;
}

/** Why the homelab got no kombify.me address, in the person's language. */
export class HomelabAddressError extends ApiRequestError {}

/** The confirmation a run asks for, or null for every other error. */
export function addressConfirmationOf(
  error: unknown,
): AddressConfirmation | null {
  if (!(error instanceof ApiRequestError) || error.status !== 409) return null;
  const details = error.details as
    | {
        reason_code?: unknown;
        address_confirmation?: Partial<AddressConfirmation>;
      }
    | undefined;
  const wanted = details?.address_confirmation;
  if (
    details?.reason_code !== "wizard_address_confirmation_required" ||
    typeof wanted?.ref !== "string" ||
    !wanted.proof
  )
    return null;
  return { ref: wanted.ref, proof: wanted.proof };
}

/**
 * What a refusal of kombify Me means for the person: `error_code` of its own
 * answer, or the closed reason Homelab names for it.
 */
function refusalText(reason: unknown): string {
  switch (reason) {
    case "wizard_address_in_progress":
      return tr("wizard.create.accountAddress.running");
    case "wizard_address_email_missing":
      return tr("wizard.create.accountAddress.emailMissing");
    case "enrollment_cap_reached":
    case "me_ingress_plan_required":
    case "address_limit_reached":
      return tr("wizard.create.accountAddress.limit");
    case "registration_identity_unavailable":
    case "registration_identity_denied":
      return tr("wizard.create.accountAddress.otherAddress");
    case "account_suspended":
    case "address_account_suspended":
      return tr("wizard.create.accountAddress.blocked");
    default:
      return tr("wizard.create.accountAddress.retry");
  }
}

const ADDRESS_REFUSALS = new Set([
  "wizard_install_zone_refused",
  "wizard_install_zone_unavailable",
  "wizard_address_in_progress",
  "wizard_address_email_missing",
]);

/** The run's refusal in the person's language, or the error as it is. */
export function addressRefusalOf(error: unknown): unknown {
  if (!(error instanceof ApiRequestError)) return error;
  const details = error.details as
    | { reason_code?: unknown; home_address_reason?: unknown }
    | undefined;
  if (
    typeof details?.reason_code !== "string" ||
    !ADDRESS_REFUSALS.has(details.reason_code)
  )
    return error;
  const reason = details.home_address_reason || details.reason_code;
  return new HomelabAddressError(refusalText(reason), {
    status: error.status,
    code: error.code,
    requestId: error.requestId,
  });
}

export async function confirmHomelabAddress(
  confirmation: AddressConfirmation,
): Promise<AddressEnrollment> {
  const method = "POST";
  const url = `${connectGatewayOrigin()}/v1/subdomains/auth/register`;
  const response = await fetchWithSessionRenewal(
    async () =>
      fetch(url, {
        method,
        body: JSON.stringify(confirmation.proof),
        cache: "no-store",
        credentials: "omit",
        signal: AbortSignal.timeout(CONFIRM_TIMEOUT_MS),
        headers: {
          accept: "application/json",
          authorization: `Bearer ${await resolveGatewayBearer(url, method)}`,
          "content-type": "application/json",
        },
      }),
    {
      viaGateway: true,
      url,
      method,
      pendingMessage: SESSION_RENEWAL_PENDING_CODE,
    },
  );
  if (!response.ok) {
    const refusal = (await response
      .clone()
      .json()
      .catch(() => null)) as { error_code?: unknown } | null;
    if (refusal?.error_code === "enrollment_key_revoked")
      return { ref: confirmation.ref };
    const error = await parseApiErrorResponse(response, { method });
    if (typeof refusal?.error_code !== "string" || error.status === 401)
      throw error;
    throw new HomelabAddressError(refusalText(refusal.error_code), {
      status: error.status,
      code: refusal.error_code,
      requestId: error.requestId,
    });
  }
  const answer = (await response.json()) as { enrollment_id?: unknown };
  return { id: String(answer.enrollment_id ?? ""), ref: confirmation.ref };
}
