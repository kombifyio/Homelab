/**
 * What kombify knows about a person's own connection to an adopted Home
 * Assistant (Gateway `GET /v1/connectors/home-assistant/instances`).
 *
 * The connection names an installation, never a container: every copy of an
 * installation carries the same name. So a match is no proof that exactly this
 * container answers. It is shown as unclear, and nothing here opens, uses or
 * ends a connection. The person does that where the connection is kept.
 */
import { resolveGatewayBearer } from "#lib/api/client.js";
import { connectGatewayOrigin } from "#lib/api/connectDevices.js";

export type AdoptedAccess =
  /** kombify holds no connection under the name of this installation. */
  | "none"
  /** One exists or may exist; whether it is this container is not proven. */
  | "unclear"
  /** The connections could not be read. */
  | "unread";

const INSTALLATION = /^home-assistant-[0-9a-f]{32}$/;
const READ_TIMEOUT_MS = 15_000;

/** Reads the Gateway's answer. Anything unexpected is no statement. */
export function adoptedAccess(
  installation: string | undefined,
  answer: unknown,
): AdoptedAccess {
  const rows = (answer as { instances?: unknown } | null)?.instances;
  if (!Array.isArray(rows)) return "unread";
  // Without a name there is nothing to compare, so nothing is ruled out.
  if (!installation || !INSTALLATION.test(installation)) return "unclear";
  for (const row of rows as (Record<string, unknown> | null)[]) {
    if (typeof row?.resourceId !== "string" || typeof row.status !== "string")
      return "unread";
    // A server's own connector can serve a Home Assistant without naming it.
    if (row.pairingSource !== "dedicated") return "unclear";
    if (row.resourceId === installation && row.status !== "revoked")
      return "unclear";
  }
  return "none";
}

/**
 * The person's token goes to kombify's Gateway only. Inside the kombify portal
 * it comes from the portal. Once `signal` ends, nothing more is asked or sent.
 */
export async function readAdoptedAccess(
  installation: string | undefined,
  signal: AbortSignal,
): Promise<AdoptedAccess> {
  try {
    signal.throwIfAborted();
    const url = `${connectGatewayOrigin()}/v1/connectors/home-assistant/instances`;
    const bearer = await resolveGatewayBearer(url);
    signal.throwIfAborted();
    const response = await fetch(url, {
      cache: "no-store",
      credentials: "omit",
      signal: AbortSignal.any([signal, AbortSignal.timeout(READ_TIMEOUT_MS)]),
      headers: {
        accept: "application/json",
        authorization: `Bearer ${bearer}`,
      },
    });
    return response.ok
      ? adoptedAccess(installation, await response.json())
      : "unread";
  } catch {
    return "unread";
  }
}
