import { fetchApi } from "./client";

export interface ServerAccess {
  server_id: string;
  host?: string;
  user?: string;
  port?: number;
  host_key_fingerprint?: string;
  user_key_fingerprint?: string;
  ssh_command?: string;
  terminal_enabled: boolean;
  manual_command_available: boolean;
  connect_ready: boolean;
  reason?: string;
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
