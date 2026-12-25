import {
  fetchApi,
  isGatewayWebSocketUrl,
  resolveGatewayBearer,
  routesThroughGateway,
} from "./client";

/** The terminal stream's WebSocket subprotocol; the server echoes only it. */
export const TERMINAL_SUBPROTOCOL = "kombify.terminal.v1";

/** One browser terminal fact; `reason` is empty while available. */
export interface TerminalFact {
  available: boolean;
  reason: string;
}

export interface ServerAccess {
  server_id: string;
  host?: string;
  user?: string;
  port?: number;
  host_key_fingerprint?: string;
  user_key_fingerprint?: string;
  ssh_command?: string;
  manual_command_available: boolean;
  connect_ready: boolean;
  /** The server shell, offered only over managed SSH. */
  host_terminal: TerminalFact;
  /**
   * A shell inside one of the server's managed application containers. Its
   * reason `turned_off` comes first: it is also the owner's switch.
   */
  application_terminal: TerminalFact;
}

export interface TerminalSession {
  session_id: string;
  stream_url: string;
  expires_at: string;
  idle_limit_seconds: number;
}

export async function getServerAccess(serverId: string): Promise<ServerAccess> {
  const response = await fetchApi<ServerAccess>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/access`,
  );
  return response.data;
}

/**
 * Opens a browser terminal on a server: its host shell, or with `container`
 * the shell of that managed service container (the server checks it is one).
 */
export async function createTerminalSession(
  serverId: string,
  container?: string,
): Promise<TerminalSession> {
  const response = await fetchApi<TerminalSession>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/terminal-sessions`,
    {
      method: "POST",
      credentials: "include",
      ...(container ? { body: JSON.stringify({ container }) } : {}),
    },
  );
  return response.data;
}

/** Whether installing an SSH key on this server goes through the Gateway. */
export function keyInstallThroughGateway(serverId: string): boolean {
  return routesThroughGateway(
    `/api/v1/servers/${encodeURIComponent(serverId)}/access/authorized-key`,
    "POST",
  );
}

/** Whether opening a terminal on this server goes through the Gateway. */
export function terminalCreateThroughGateway(serverId: string): boolean {
  return routesThroughGateway(
    `/api/v1/servers/${encodeURIComponent(serverId)}/terminal-sessions`,
    "POST",
  );
}

/**
 * Opens a session's stream. A browser cannot set Authorization on a
 * WebSocket, so through the Gateway it offers its API token as the
 * subprotocol `bearer.<jwt>` beside `kombify.terminal.v1`; the Gateway
 * validates, lifts and strips it. The token is offered to no other origin.
 */
export async function openTerminalStream(
  streamUrl: string,
): Promise<WebSocket> {
  if (!isGatewayWebSocketUrl(streamUrl)) {
    return new WebSocket(streamUrl, TERMINAL_SUBPROTOCOL);
  }
  const token = await resolveGatewayBearer(streamUrl);
  return new WebSocket(streamUrl, [TERMINAL_SUBPROTOCOL, `bearer.${token}`]);
}

export async function authorizeServerSSHKey(
  serverId: string,
  walletItemId: string,
): Promise<ServerAccess> {
  const response = await fetchApi<ServerAccess>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/access/authorized-key`,
    {
      method: "POST",
      credentials: "include",
      body: JSON.stringify({ wallet_item_id: walletItemId, confirm: true }),
    },
  );
  return response.data;
}

/** The owner's switch for both browser terminals of a server. */
export async function setServerTerminalAccess(
  serverId: string,
  enabled: boolean,
): Promise<ServerAccess> {
  const response = await fetchApi<ServerAccess>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/terminal-access`,
    {
      method: "PUT",
      credentials: "include",
      body: JSON.stringify({ enabled }),
    },
  );
  return response.data;
}

export interface ServerAgentActions {
  server_id: string;
  /** False while every change an agent starts on this server is refused. */
  enabled: boolean;
}

function agentActionsPath(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}/agent-actions`;
}

export async function getServerAgentActions(
  serverId: string,
): Promise<ServerAgentActions> {
  const response = await fetchApi<ServerAgentActions>(
    agentActionsPath(serverId),
  );
  return response.data;
}

/** The owner's switch for the changes agents start on a server. */
export async function setServerAgentActions(
  serverId: string,
  enabled: boolean,
): Promise<ServerAgentActions> {
  const response = await fetchApi<ServerAgentActions>(
    agentActionsPath(serverId),
    {
      method: "PUT",
      credentials: "include",
      body: JSON.stringify({ enabled }),
    },
  );
  return response.data;
}
