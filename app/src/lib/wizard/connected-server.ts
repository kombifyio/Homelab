/**
 * A homelab without kombify Cloud gets its kombify.me address from its own
 * server, before it is created. A server that is not connected yet is therefore
 * connected at Create, and the draft keeps which one it was: it counts only
 * while the person still means the same server.
 */
import type { StackConfig } from "./types";

/** What names the server to connect, or "" when Create cannot connect it. */
export function connectTarget(config: StackConfig): string {
  const { mode, remote } = config.serverProvisioning;
  if (mode === "install-command") return "command";
  const host = remote.host.trim().toLowerCase();
  if (mode !== "connect-remote" || !host) return "";
  return `${remote.sshUser.trim() || "root"}@${host}:${remote.sshPort || 22}`;
}

/** The server that was connected for this creation, or "". */
export function connectedServerId(config: StackConfig): string {
  const connected = config.serverProvisioning.connectedServer;
  return connected && connected.target === connectTarget(config)
    ? connected.serverId
    : "";
}
