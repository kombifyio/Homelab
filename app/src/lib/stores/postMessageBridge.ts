import { browser } from "$app/env";
import { goto } from "$app/navigation";
import { theme } from "./theme";
import { setStackIdentity, type StackIdentity } from "./stackIdentity";
import {
  hostNavigationRequested,
  isSafeInternalPath,
  withHostNavigation,
} from "#lib/embedded-navigation.js";
import {
  TOOL_ID,
  configurePortalOrigins,
  clearPortalOrigins,
  readPortalMessage,
  resetViewContext,
  sendToPortal,
} from "./post-message-bridge/transport";
import {
  CREATION_EMBED_PATH,
  parseCreationCommand,
  type CreationCommand,
} from "#lib/creation/core/embed-contract.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  handleAuthToken,
  handleAuthError,
  handleGatewayToken,
  handleGatewayTokenError,
  rejectAuthWaiters,
  rejectGatewayTokenWaiters,
} from "./post-message-bridge/portal-tokens";
import {
  clearPendingAiHandovers,
  handleAiHandoverAcknowledgement,
} from "./post-message-bridge/ai-handover";

export {
  isEmbeddedFrame,
  publishViewContext,
  requestPortalNavigation,
  sendToPortal,
} from "./post-message-bridge/transport";
export {
  type AuthTokenRequestOptions,
  PortalAuthError,
  requestAuthToken,
  requestGatewayToken,
} from "./post-message-bridge/portal-tokens";
export {
  type AiErrorHandoverFailure,
  type AiErrorHandoverRequest,
  type AiErrorHandoverUpdate,
  aiErrorHandoverAvailable,
  cancelAiErrorHandoverUpdates,
  createAiErrorHandoverCorrelation,
  requestAiErrorHandover,
} from "./post-message-bridge/ai-handover";

/** Same payload as `@kombify/embed` `PORTAL_CHROME_HOST_SHELL`. */
const PORTAL_EMBED_CHROME = {
  overlayControls: "host",
  companion: "host",
} as const;

let initialized = false;
const hostRefreshListeners = new Set<() => void>();
const viewContextRequestListeners = new Set<() => void>();
const creationCommandListeners = new Set<(command: CreationCommand) => void>();
let resizeObserver: ResizeObserver | null = null;

/**
 * Initialize the postMessage bridge. Only activates when running in an iframe.
 * @param portalOrigin — The exact expected origin of the parent portal.
 *                        If not provided, only known default origins or local dev origins are inferred.
 */
export function initBridge(portalOrigin?: string): void {
  if (!browser || initialized) return;
  if (window.parent === window) return; // Not in iframe

  initialized = true;
  configurePortalOrigins(portalOrigin);

  window.addEventListener("message", handleMessage);

  // Notify parent that the app is ready
  sendToPortal({ type: "ready", tool: TOOL_ID, chrome: PORTAL_EMBED_CHROME });

  // Auto-resize: observe document height changes and notify parent
  startResizeObserver();
}

/** Tear down the bridge (for cleanup). */
export function destroyBridge(): void {
  if (!browser || !initialized) return;
  initialized = false;
  clearPortalOrigins();
  window.removeEventListener("message", handleMessage);
  resizeObserver?.disconnect();
  resizeObserver = null;
  rejectAuthWaiters(new Error(tr("ui.postMessageBridge.bridgeDestroyed")));
  rejectGatewayTokenWaiters(
    new Error(tr("ui.postMessageBridge.bridgeDestroyed")),
  );
  clearPendingAiHandovers();
  resetViewContext();
}

/**
 * Run `listener` whenever the host asks the frame to re-read its data. The
 * request arrives through the bridge's own origin-checked message handler, so
 * callers never listen to raw window messages. Returns the unsubscribe.
 */
export function onHostRefresh(listener: () => void): () => void {
  hostRefreshListeners.add(listener);
  return () => {
    hostRefreshListeners.delete(listener);
  };
}

/**
 * Run `listener` whenever the host asks for the current view context. Same
 * contract as `onHostRefresh`: the request is read by the bridge's own
 * origin-checked handler. Returns the unsubscribe.
 */
export function onViewContextRequest(listener: () => void): () => void {
  viewContextRequestListeners.add(listener);
  return () => {
    viewContextRequestListeners.delete(listener);
  };
}

/** Run `listener` for each creation command the host sends. Returns the unsubscribe. */
export function onCreationCommand(
  listener: (command: CreationCommand) => void,
): () => void {
  creationCommandListeners.add(listener);
  return () => {
    creationCommandListeners.delete(listener);
  };
}

function handleMessage(event: MessageEvent): void {
  const data = readPortalMessage(event);
  if (!data) return;

  switch (data.type) {
    case "navigate":
      if (typeof data.path === "string" && isSafeInternalPath(data.path)) {
        const current = new URL(window.location.href);
        const hosted = hostNavigationRequested(current);
        const path = hosted ? withHostNavigation(data.path) : data.path;
        // A section change has a history entry in Cloud. A click on the
        // open tab does not. Keep the detail a reset just navigated away
        // from, but never push an identical page or a creation dialog.
        current.searchParams.delete("embedded");
        const resetFromDetail =
          data.reset === true && new URL(path, current).href !== current.href;
        goto(path, {
          replaceState:
            (hosted && !resetFromDetail) || path.startsWith(CREATION_EMBED_PATH),
        });
      }
      break;

    case "refresh":
      window.location.reload();
      break;

    case "host-refresh":
      for (const listener of [...hostRefreshListeners]) {
        try {
          listener();
        } catch {
          // A page callback must not break the authenticated bridge.
        }
      }
      break;

    case "view-context-request":
      for (const listener of [...viewContextRequestListeners]) {
        try {
          listener();
        } catch {
          // A page callback must not break the authenticated bridge.
        }
      }
      break;

    case "creation-command": {
      const command = parseCreationCommand(data);
      if (!command) break;
      for (const listener of [...creationCommandListeners]) {
        try {
          listener(command);
        } catch {
          // A page callback must not break the authenticated bridge.
        }
      }
      break;
    }

    case "theme":
      if (data.value === "dark" || data.value === "light") {
        theme.setHostTheme(data.value);
      }
      if (data.systemCardShape === "square" || data.systemCardShape === "app") {
        theme.setSystemCardShape(data.systemCardShape);
      }
      // Optional since 2026-08-19: the portal may push the finish axis
      // (KOMBIFY-DESIGN-SYSTEM-STANDARD §4 host design context — the top
      // tier, this embedding only). Absent or unknown values are ignored,
      // so older portals keep working unchanged.
      theme.setHostFinish(data.finish);
      break;

    case "identity":
      setStackIdentity(isStackIdentity(data.value) ? data.value : null);
      break;

    case "auth-token":
      handleAuthToken(data);
      break;

    case "gateway-token":
      handleGatewayToken(data);
      break;

    case "auth-error":
      handleAuthError(data);
      break;

    case "gateway-token-error":
      handleGatewayTokenError(data);
      break;

    case "ai-handover-ack":
      handleAiHandoverAcknowledgement(data);
      break;
  }
}

function isStackIdentity(value: unknown): value is StackIdentity {
  if (!value || typeof value !== "object") return false;
  const candidate = value as Record<string, unknown>;

  return (
    typeof candidate.name === "string" &&
    typeof candidate.characterId === "string" &&
    typeof candidate.animationStyle === "string"
  );
}

function startResizeObserver(): void {
  resizeObserver = new ResizeObserver(() => {
    const height = document.documentElement.scrollHeight;
    sendToPortal({ type: "resize", height });
  });
  resizeObserver.observe(document.documentElement);
}
