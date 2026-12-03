/**
 * kombify Cloud Stack Identity, read and written through the Gateway's
 * `/v1/cloud` route (Cloud `/api/v1/stack-identity`, StackIdentityV1) with the
 * signed-in user's own Gateway token. Homelab never calls Cloud directly and
 * never holds a service credential for it.
 *
 * Without a Gateway token (self-hosted Homelab without kombify Cloud, or a
 * signed-out session) Cloud is "unavailable" and Homelab stays the only
 * authority (STACKKITS-PRODUCT-BOUNDARY-STANDARD.md §10.8).
 */
import type { StackIdentityV2 } from "@kombiverselabs/design/stack-identity/v2";
import { getGatewayToken } from "#lib/auth/gateway-auth.js";
import { connectGatewayOrigin } from "./connectDevices";

export type { StackIdentityV2 };

/**
 * Cloud's StackIdentityV1 wire form (the fields Homelab syncs). `v2` is the
 * stack_identity.v2 record, or null while the identity has only the v1
 * fields (the v1 fallback).
 */
export interface CloudStackIdentityV1 {
  revision: number;
  name: string;
  character_id: string;
  animation_style: string;
  animation_enabled: boolean;
  icon_style: string;
  glow_color_override: string | null;
  v2: StackIdentityV2 | null;
  updated_at: string;
}

/**
 * The body of Cloud's PUT. With `v2`, Cloud derives the name and every v1
 * field from the record.
 */
export type CloudStackIdentityPatch = Partial<
  Omit<CloudStackIdentityV1, "revision" | "updated_at" | "v2">
> & { name: string; v2?: StackIdentityV2 };

/**
 * A stack_identity.v2 record, passed through untouched: the Homelab backend
 * validates it strictly against the closed design sets, and a record never
 * loses a field this client's design version does not know (a later Cloud
 * may add one). Anything else is no v2 record.
 */
export function readStackIdentityV2(value: unknown): StackIdentityV2 | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  return (value as { version?: unknown }).version === "stack_identity.v2"
    ? (value as StackIdentityV2)
    : null;
}

export type CloudStackIdentityRead =
  | { state: "found"; identity: CloudStackIdentityV1 }
  | { state: "missing" }
  | { state: "unavailable"; reason: string };

export type CloudStackIdentityWrite =
  | { state: "saved"; identity: CloudStackIdentityV1 }
  | { state: "conflict" }
  | { state: "unavailable"; reason: string };

interface CloudStackIdentityDeps {
  fetchImpl?: typeof fetch;
  getToken?: () => Promise<string>;
}

function endpoint(): string {
  return `${connectGatewayOrigin()}/v1/cloud/stack-identity`;
}

async function bearer(getToken: () => Promise<string>): Promise<string | null> {
  try {
    return await getToken();
  } catch {
    return null;
  }
}

function parseIdentity(value: unknown): CloudStackIdentityV1 | null {
  if (!value || typeof value !== "object") return null;
  const raw = value as Record<string, unknown>;
  if (
    typeof raw.revision !== "number" ||
    typeof raw.name !== "string" ||
    typeof raw.updated_at !== "string"
  ) {
    return null;
  }
  let v2: StackIdentityV2 | null = null;
  if (raw.v2 !== undefined && raw.v2 !== null) {
    const parsedV2 = readStackIdentityV2(raw.v2);
    if (!parsedV2) return null;
    v2 = parsedV2;
  }
  return {
    revision: raw.revision,
    name: raw.name,
    character_id: typeof raw.character_id === "string" ? raw.character_id : "",
    animation_style:
      typeof raw.animation_style === "string" ? raw.animation_style : "",
    animation_enabled: raw.animation_enabled !== false,
    icon_style: typeof raw.icon_style === "string" ? raw.icon_style : "",
    glow_color_override:
      typeof raw.glow_color_override === "string"
        ? raw.glow_color_override
        : null,
    v2,
    updated_at: raw.updated_at,
  };
}

export async function readCloudStackIdentity(
  deps: CloudStackIdentityDeps = {},
): Promise<CloudStackIdentityRead> {
  const token = await bearer(deps.getToken ?? getGatewayToken);
  if (!token)
    return { state: "unavailable", reason: "gateway_auth_unavailable" };
  let response: Response;
  try {
    response = await (deps.fetchImpl ?? fetch)(endpoint(), {
      method: "GET",
      headers: { Authorization: `Bearer ${token}`, Accept: "application/json" },
    });
  } catch {
    return { state: "unavailable", reason: "network" };
  }
  if (response.status === 404) {
    // Cloud answers identity_not_found with a 404; a Gateway 404 for an
    // unknown route carries no such code and is not "no identity".
    const body = (await response.json().catch(() => null)) as {
      error_code?: string;
    } | null;
    return body?.error_code === "identity_not_found"
      ? { state: "missing" }
      : { state: "unavailable", reason: "route_not_found" };
  }
  if (!response.ok) {
    return { state: "unavailable", reason: `http_${response.status}` };
  }
  const identity = parseIdentity(await response.json().catch(() => null));
  return identity
    ? { state: "found", identity }
    : { state: "unavailable", reason: "invalid_payload" };
}

export async function writeCloudStackIdentity(
  patch: CloudStackIdentityPatch,
  ifMatch: number,
  deps: CloudStackIdentityDeps = {},
): Promise<CloudStackIdentityWrite> {
  const token = await bearer(deps.getToken ?? getGatewayToken);
  if (!token)
    return { state: "unavailable", reason: "gateway_auth_unavailable" };
  let response: Response;
  try {
    response = await (deps.fetchImpl ?? fetch)(endpoint(), {
      method: "PUT",
      headers: {
        Authorization: `Bearer ${token}`,
        Accept: "application/json",
        "Content-Type": "application/json",
        "If-Match": `"${ifMatch}"`,
      },
      body: JSON.stringify(patch),
    });
  } catch {
    return { state: "unavailable", reason: "network" };
  }
  if (response.status === 412) return { state: "conflict" };
  if (!response.ok) {
    return { state: "unavailable", reason: `http_${response.status}` };
  }
  const identity = parseIdentity(await response.json().catch(() => null));
  return identity
    ? { state: "saved", identity }
    : { state: "unavailable", reason: "invalid_payload" };
}
