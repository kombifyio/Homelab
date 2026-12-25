import {
  createServerConnection,
  type ServerLocationClass,
} from "#lib/api/tunnel.js";
import { getGuardBinaryPins } from "#lib/api/workers.js";
import { generateInstallerConnectCommand } from "./requirements";

export interface ServerConnectCommand {
  command: string;
  pairing: string;
  expiresAt: string;
  /** This self-hosted Homelab has no HTTPS address a server could reach. */
  addressMissing: boolean;
}

/**
 * The command that connects a server to this Homelab. It prepares an
 * account-level pairing: no deployment and no operated change is created.
 */
export async function prepareServerConnectCommand(
  environmentClass?: ServerLocationClass,
): Promise<ServerConnectCommand> {
  const connection = await createServerConnection(environmentClass);
  if (connection.address_missing === true)
    return { command: "", pairing: "", expiresAt: "", addressMissing: true };
  // The installer, in kombify Cloud too: `stackkit connect` is no command on
  // a server that has nothing of kombify yet.
  const command =
    connection.lan_pin || connection.command
      ? generateInstallerConnectCommand(
          connection.registry_url,
          connection.lan_pin,
          await getGuardBinaryPins(),
        )
      : "";
  if (
    !command ||
    !connection.pairing ||
    !Number.isFinite(Date.parse(connection.expires_at))
  )
    throw new Error("Connection setup unavailable");
  return {
    command,
    pairing: connection.pairing,
    expiresAt: connection.expires_at,
    addressMissing: false,
  };
}
