/**
 * postMessage Bridge for Embedded Mode
 *
 * Provides bidirectional communication between the embedded app (iframe)
 * and the parent kombify Cloud Portal.
 *
 * Inbound messages (portal → app):
 *   { type: 'navigate', path: '/stacks/abc' } (reset: true for a repeated tab)
 *   { type: 'refresh' }            full reload of the frame
 *   { type: 'host-refresh' }       re-read the data on screen without a reload
 *                                  (the host started or changed something the
 *                                  frame would otherwise only see on its poll)
 *   { type: 'theme', value: 'dark' | 'light' }
 *     with optional systemCardShape: 'square' | 'app'
 *     with optional finish: 'kombify'|'liquid'|'frost'|'expressive'|'aurora'
 *     (since 2026-08-19 — the §4 host design context; unknown/absent values
 *     are ignored so older portals stay compatible)
 *   { type: 'identity', value: { name, characterId, animationStyle } }
 *   { type: 'auth-token', token: '<sso-jwt>' }
 *   { type: 'auth-error', error: '...' }
 *   { type: 'gateway-token', token: '<auth0-api-access-token>', audience: 'https://api.kombify.io', expiresAt?: number }
 *   { type: 'gateway-token-error', error: '...' }
 *   { type: 'ai-handover-ack', correlation_id: '...', status: 'accepted' | 'session-ready' | 'failed', ... }
 *   { type: 'view-context-request' }   the host asks for the current view
 *                                      context (after `ready`, after a frame load)
 *   { type: 'creation-command', schema: 'homelab.creation-event/v1', command, ... }
 *     the embedded creation module's commands (see `#lib/creation/core`)
 *
 * Outbound messages (app → portal):
 *   { type: 'ready', tool: 'kombifystack', chrome: { overlayControls, companion } }
 *   { type: 'homelab-navigation', tool: 'kombifystack', schema: 'homelab.navigation/v1', sections, active }
 *   { type: 'homelab-navigation', tool: 'kombifystack', schema: 'homelab.navigation/v1', cleared: true }
 *   { type: 'navigate', path: '/some/portal/path' }
 *   { type: 'resize', height: number }
 *   { type: 'auth-request', tool: 'kombifystack' }
 *   { type: 'gateway-token-request', tool: 'kombifystack', audience: 'https://api.kombify.io' }
 *   { type: 'ai-handover', tool: 'kombifystack', ... }
 *   { type: 'view-context', tool: 'kombifystack', schema: 'kombify.view-context.v1', seq, route, title, ... }
 *     the page and object the user is looking at, ids and codes only
 *     (see `#lib/view-context.ts`)
 *   { type: 'creation-event', schema: 'homelab.creation-event/v1', event, ... }
 */

import { browser } from "$app/env";
import {
  VIEW_CONTEXT_SCHEMA,
  sanitizeViewContext,
  type ViewContextInput,
} from "#lib/view-context.js";

export const TOOL_ID = "kombifystack";
const DEFAULT_PORTAL_ORIGINS = [
  "https://app.kombify.io",
  "https://dashboard.kombify.io",
  "https://kombify.io",
  "https://kombify.dev",
];

export interface PortalMessage {
  type: string;
  [key: string]: unknown;
}

// Monotone per document, so the host can order messages and drop a late one.
let viewContextSeq = 0;
let lastViewContextSignature = "";
let allowedOrigins = new Set<string>();
let targetOrigin: string | null = null;

function normalizeOrigin(raw: string | null | undefined): string | null {
  if (!raw) return null;

  try {
    const url = new URL(raw);
    if (url.protocol === "http:" || url.protocol === "https:") {
      return url.origin;
    }
  } catch {
    return null;
  }

  return null;
}

function resolvePortalOrigins(portalOrigin?: string): string[] {
  const origins: string[] = [];
  const addConfigured = (origin: string | null) => {
    if (origin && !origins.includes(origin)) origins.push(origin);
  };

  const explicitOrigin = normalizeOrigin(portalOrigin);
  if (explicitOrigin) return [explicitOrigin];

  const ancestorOrigins = window.location.ancestorOrigins;
  if (ancestorOrigins && ancestorOrigins.length > 0) {
    const ancestorOrigin = normalizeOrigin(ancestorOrigins[0]);
    if (ancestorOrigin) return [ancestorOrigin];
  }

  const referrerOrigin = normalizeOrigin(document.referrer);
  if (referrerOrigin) return [referrerOrigin];

  for (const origin of DEFAULT_PORTAL_ORIGINS) {
    addConfigured(normalizeOrigin(origin));
  }

  return origins;
}

export function configurePortalOrigins(portalOrigin?: string): void {
  const origins = resolvePortalOrigins(portalOrigin);
  allowedOrigins = new Set(origins);
  targetOrigin = origins[0] ?? null;
}

export function clearPortalOrigins(): void {
  allowedOrigins = new Set();
  targetOrigin = null;
}

export function readPortalMessage(
  event: MessageEvent,
): PortalMessage | undefined {
  if (event.source !== window.parent) return;

  // Validate origin against the inferred/configured parent portal allow-list.
  if (allowedOrigins.size > 0 && !allowedOrigins.has(event.origin)) return;

  const data = event.data as PortalMessage;
  if (!data || typeof data.type !== "string") return;
  return data;
}

export function resetViewContext(): void {
  lastViewContextSignature = "";
}

/** True when this document runs inside a host page (the Cloud frame). */
export function isEmbeddedFrame(): boolean {
  return browser && window.parent !== window;
}

/**
 * Tell the host which page and object the user is looking at. The input is
 * reduced to ids and short codes first (`sanitizeViewContext`), so nothing a
 * page holds beyond that can reach the host. A message equal to the last one
 * is skipped unless `force` (the host asked, or refreshed); `cleared` tells
 * the host the app has nothing to describe. Returns whether a message was sent.
 */
export function publishViewContext(
  input: ViewContextInput,
  options: { force?: boolean; cleared?: boolean } = {},
): boolean {
  if (!isEmbeddedFrame()) return false;

  const body = sanitizeViewContext(
    options.cleared ? { route: input.route, title: input.title } : input,
  );
  const signature = `${options.cleared ? "cleared:" : ""}${JSON.stringify(body)}`;
  if (!options.force && signature === lastViewContextSignature) return false;

  lastViewContextSignature = signature;
  viewContextSeq += 1;
  sendToPortal({
    type: "view-context",
    tool: TOOL_ID,
    schema: VIEW_CONTEXT_SCHEMA,
    seq: viewContextSeq,
    ...(options.cleared ? { cleared: true } : {}),
    ...body,
  });
  return true;
}

/** Send a message to the parent portal. */
export function sendToPortal(msg: PortalMessage): void {
  if (!browser || window.parent === window) return;
  if (!targetOrigin) {
    configurePortalOrigins();
  }
  if (!targetOrigin) return;
  window.parent.postMessage(msg, targetOrigin);
}

/** Request the portal to navigate to a path. */
export function requestPortalNavigation(path: string): void {
  sendToPortal({ type: "navigate", path });
}
