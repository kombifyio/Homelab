import { parseApiError } from "#lib/api/errors.js";
import { startGatewayStepUp } from "#lib/auth/gateway-auth.js";
import { tr } from "#lib/i18n.svelte.js";

/**
 * What to tell the owner after a refused step that only they in person may take
 * (recovery, the key of the backups), or null while the page
 * leaves for the fresh sign-in the server asked for. The owner starts the step
 * again after it; nothing repeats on its own.
 */
export async function recoveryRefusal(
  cause: unknown,
  fallback: string,
): Promise<string | null> {
  const details = parseApiError(cause).details as
    { reason_code?: unknown } | null | undefined;
  const reason = String(details?.reason_code ?? "");
  if (reason.endsWith("_owner_person_only"))
    return tr("ui.privilegedRoute.personOnly");
  if (!reason.endsWith("_step_up_required")) return fallback;
  const { pathname, search, hash } = window.location;
  const started = await startGatewayStepUp({
    returnTo: `${pathname}${search}${hash}`,
  }).catch(() => false);
  return started ? null : tr("ui.privilegedRoute.stepUpUnavailable");
}
