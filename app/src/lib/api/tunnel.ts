/**
 * Tunnel / Registry URL API
 *
 * Provides the "worker registry" URL that workers should use to reach the Core.
 */

import { fetchApi } from "./client";

export type TunnelMode = "auto" | "local" | "tunnel" | "tailscale" | "custom";

export interface RegistryUrlResult {
  url: string;
  mode: TunnelMode | string;
  /** Complete secret-free command from the configured control plane. */
  connect_command: string;
  /** Key pin of the private-LAN bridge, present only when url is that bridge. */
  lan_pin?: string;
  /** This self-hosted Homelab has no HTTPS address a server could reach yet. */
  address_missing?: boolean;
}

export interface LocalLANBridgeStatus {
  enabled: boolean;
  origin?: string;
  pin?: string;
  address?: string;
  port: number;
  mode: string;
  error?: string;
}

/**
 * Fetch the best public URL for worker registration.
 *
 * Backend endpoint: GET /api/v1/tunnel/registry-url
 */
export async function getWorkerRegistryUrl(): Promise<RegistryUrlResult> {
  const res = await fetchApi<RegistryUrlResult>("/api/v1/tunnel/registry-url");
  return res.data;
}

export async function setLocalLANBridge(
  enabled: boolean,
): Promise<LocalLANBridgeStatus> {
  const res = await fetchApi<LocalLANBridgeStatus>(
    "/api/v1/client/lan-bridge",
    { method: "PUT", body: JSON.stringify({ enabled }) },
  );
  return res.data;
}

export interface GuardReinstallCommand {
  linux: string;
  expires_at?: string;
}

/**
 * Mint the command that reinstalls the Guard of an enrolled server in place.
 * Its capability only downloads the Guard; the enrollment stays as it is.
 *
 * Backend endpoint: POST /api/v1/tunnel/install-command (mode reinstall-guard)
 */
export async function createGuardReinstallCommand(): Promise<GuardReinstallCommand> {
  const res = await fetchApi<GuardReinstallCommand>(
    "/api/v1/tunnel/install-command",
    { method: "POST", body: JSON.stringify({ mode: "reinstall-guard" }) },
  );
  return res.data;
}

export interface ServerConnection {
  command: string;
  pairing: string;
  expires_at: string;
  registry_url: string;
  lan_pin: string;
  address_missing?: boolean;
}

export type ServerLocationClass = "local" | "cloud";

/** Prepare a connect-only pairing using the existing install-command authority. */
export async function createServerConnection(
  environmentClass?: ServerLocationClass,
): Promise<ServerConnection> {
  const payload: { mode: "connect"; environment_class?: ServerLocationClass } = {
    mode: "connect",
  };
  if (environmentClass) {
    payload.environment_class = environmentClass;
  }
  const response = await fetchApi<ServerConnection>(
    "/api/v1/tunnel/install-command",
    { method: "POST", body: JSON.stringify(payload) },
  );
  return response.data;
}
