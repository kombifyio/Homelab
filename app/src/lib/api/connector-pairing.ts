/**
 * The pairing text of a server's kombify connector.
 *
 * The person's own session asks the Gateway for it, and it stays in this page
 * until they copied it: it holds a one-time credential, so it is never sent to
 * Homelab, stored, logged or shown.
 */
import { resolveGatewayBearer } from "./client";
import { connectGatewayOrigin } from "./connectDevices";
import {
  fetchWithSessionRenewal,
  SESSION_RENEWAL_PENDING_CODE,
} from "#lib/auth/session-renewal.svelte.js";
import type { MessageKey } from "#lib/i18n.svelte.js";

const CREATE_TIMEOUT_MS = 20_000;

export interface ConnectorPairing {
  /** What the person pastes at the hidden prompt on the server. Secret. */
  text: string;
  expiresAt: string;
}

/** Why there is no pairing text. It carries nothing of the answer. */
export class ConnectorPairingError extends Error {
  constructor(readonly messageKey: MessageKey) {
    super("The connector pairing was not created");
  }
}

function refusalKey(status: number, reason: unknown): MessageKey {
  switch (reason) {
    case "homelab_server_already_bound":
    case "connector_instance_exists":
      return "ui.serverAccess.connectorPairExists";
    case "homelab_manage_required":
      return "ui.serverAccess.connectorPairNotAllowed";
    case "homelab_server_not_found":
    case "homelab_server_binding_owner_required":
      return "ui.serverAccess.connectorPairServerUnknown";
  }
  return status === 409
    ? "ui.serverAccess.connectorPairExists"
    : "ui.serverAccess.connectorPairFailed";
}

/** The name kombify gives a server's connection, as Companion Studio does. */
function resourceIdOf(serverId: string): string {
  return `server-${serverId}`
    .toLowerCase()
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/-+$/, "");
}

export async function createConnectorPairing(
  serverId: string,
  serverName: string,
): Promise<ConnectorPairing> {
  const method = "POST";
  const url = `${connectGatewayOrigin()}/v1/connectors/homelab/instances`;
  const response = await fetchWithSessionRenewal(
    async () =>
      fetch(url, {
        method,
        body: JSON.stringify({
          resourceId: resourceIdOf(serverId),
          serverId,
          ...(serverName ? { displayName: `Homelab ${serverName}` } : {}),
        }),
        cache: "no-store",
        credentials: "omit",
        signal: AbortSignal.timeout(CREATE_TIMEOUT_MS),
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
  const answer = (await response.json().catch(() => null)) as {
    reason?: unknown;
    bootstrap?: { command?: unknown; expiresAt?: unknown };
  } | null;
  if (!response.ok)
    throw new ConnectorPairingError(
      refusalKey(response.status, answer?.reason),
    );
  const text = answer?.bootstrap?.command;
  const expiresAt = answer?.bootstrap?.expiresAt;
  if (
    typeof text !== "string" ||
    !text ||
    typeof expiresAt !== "string" ||
    !Number.isFinite(Date.parse(expiresAt))
  )
    throw new ConnectorPairingError("ui.serverAccess.connectorPairFailed");
  return { text, expiresAt };
}
