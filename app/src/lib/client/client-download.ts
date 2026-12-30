// The one client app this web app can hand out today: Homelab Runtime for Windows. Android, iOS
// and macOS have no public download. GitHub serves the file itself; Homelab Runtime never serves
// or redirects a download (Render download prohibition).
import type { DeploymentMode } from "#lib/api/auth.js";
import { inClientShell } from "#lib/client/shell-bridge.js";

const RELEASES = "https://github.com/kombifyio/Homelab/releases";

/**
 * Where the Windows client downloads from, or null where offering it makes no sense: inside another
 * app (kombify Cloud embeds this UI and has its own download menu) and inside a Windows shell that
 * already is the client. With a kombify account it is the edition that signs in with it; without
 * one it is the edition that needs no account and also opens the person's own server.
 */
export function windowsClientDownload(
  deploymentMode: DeploymentMode,
  embedded: boolean,
): string | null {
  if (typeof window === "undefined") return null;
  if (embedded || window.parent !== window || inClientShell()) return null;
  return deploymentMode === "saas"
    ? `${RELEASES}/download/windows-cloud-beta/kombify-Homelab-Cloud-Setup.exe`
    : `${RELEASES}/latest/download/kombify-Homelab-Setup.exe`;
}

/** Starts the download beside the page, so an unsaved form or wizard draft on it stays. */
export function startClientDownload(url: string): void {
  window.open(url, "_blank", "noopener");
}
