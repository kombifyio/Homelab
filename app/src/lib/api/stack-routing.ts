import { fetchApi } from "./client";

/**
 * Revisioned custom-domain routing API for a StackKit deployment
 * (`internal/routes/stacks/routing_handlers.go`, `pkg/stackrouting/types.go`).
 *
 * Adding an additional custom domain keeps the homelab's primary sign-in
 * address untouched so passkeys and existing sessions keep working
 * (D-2026-12-16-07). Every mutation requires an `Idempotency-Key` header and
 * supports optimistic concurrency via `If-Match`.
 */

export const STACK_ROUTING_MODE_CUSTOM_DOMAIN = "custom-domain" as const;
export const MAX_ADDITIONAL_DOMAINS = 16;

export interface StackRoutingProvenance {
  source: string;
  dns_provider: string;
  zone_id?: string;
  external_domain_id?: string;
}

export interface StackRoutingAdditionalDomain {
  domain: string;
  provenance: StackRoutingProvenance;
}

export interface StackRoutingDNSRecord {
  name: string;
  type: string;
  values: string[];
  proxied?: boolean;
}

export interface StackRoutingTLSExpectation {
  hostname?: string;
  issuer?: string;
  fingerprint_sha256?: string;
}

export interface StackRoutingExpectations {
  dns: StackRoutingDNSRecord[];
  tls: StackRoutingTLSExpectation;
}

export type StackRoutingRolloutStatus =
  | "not_requested"
  | "pending"
  | "completed"
  | "failed"
  | string;

export interface StackRoutingDesiredState {
  stack_id: string;
  server_id: string;
  lease_id?: string;
  revision: number;
  mode: string;
  domain: string;
  additional_domains?: StackRoutingAdditionalDomain[];
  removed_additional_domains?: string[];
  provenance: StackRoutingProvenance;
  expectations: StackRoutingExpectations;
  rollout_status: StackRoutingRolloutStatus;
  rollout_job_id?: string;
  reason_code?: string;
  created_at: string;
  updated_at: string;
}

export interface StackRoutingObservedState {
  status: string;
  applied: boolean;
  applied_revision: number;
}

export interface StackRoutingRolloutState {
  status: StackRoutingRolloutStatus;
  job_id?: string;
  reason_code?: string;
}

export interface StackRoutingView {
  desired: StackRoutingDesiredState;
  observed: StackRoutingObservedState;
  rollout: StackRoutingRolloutState;
  idempotent_replay?: boolean;
}

export interface StackRoutingTarget {
  stack_id: string;
  server_id: string;
  lease_id: string;
  role: string;
  provider: string;
  address?: string;
  lifecycle_state: string;
  connection_state: string;
}

export interface PutStackRoutingRequest {
  server_id: string;
  lease_id?: string;
  mode?: typeof STACK_ROUTING_MODE_CUSTOM_DOMAIN;
  domain: string;
  provenance: StackRoutingProvenance;
  expectations?: StackRoutingExpectations;
  ensure_rollout: boolean;
}

export interface StackRoutingMutationOptions {
  idempotencyKey?: string;
  expectedRevision?: number;
}

function routingPath(stackId: string): string {
  return `/api/v1/stacks/${encodeURIComponent(stackId)}/routing`;
}

function checkedView(answer: StackRoutingView | undefined): StackRoutingView {
  if (
    !answer ||
    !answer.desired ||
    typeof answer.desired.domain !== "string" ||
    typeof answer.desired.revision !== "number"
  ) {
    throw new Error("Invalid stack routing answer");
  }
  return answer;
}

export function newRoutingIdempotencyKey(
  action: "add" | "remove",
  stackId: string,
  domain: string,
): string {
  const unique =
    typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
      ? crypto.randomUUID()
      : `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
  const safeStack = stackId.replace(/[^a-zA-Z0-9._-]/g, "").slice(0, 48);
  const safeDomain = domain.replace(/[^a-zA-Z0-9.-]/g, "").slice(0, 80);
  return `routing-${action}-${safeStack}-${safeDomain}-${unique}`.slice(0, 256);
}

/** Normalize user-entered domain input (strip scheme, path, trailing dot). */
export function normalizeCustomDomainInput(raw: string): string {
  let value = raw.trim().toLowerCase();
  value = value.replace(/^https?:\/\//, "");
  const slashIndex = value.indexOf("/");
  if (slashIndex !== -1) value = value.slice(0, slashIndex);
  const portIndex = value.indexOf(":");
  if (portIndex !== -1) value = value.slice(0, portIndex);
  return value.replace(/\.+$/, "").trim();
}

const DNS_LABEL_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

/** Basic client-side hostname validation matching backend `validateDomain`. */
export function isValidCustomDomain(domain: string): boolean {
  if (!domain || domain.length > 253 || /[/:@_ \\]/.test(domain)) return false;
  const labels = domain.split(".");
  if (labels.length < 2) return false;
  return labels.every((label) => DNS_LABEL_PATTERN.test(label));
}

export async function getStackRouting(
  stackId: string,
  signal?: AbortSignal,
): Promise<StackRoutingView> {
  const response = await fetchApi<StackRoutingView>(routingPath(stackId), {
    signal,
  });
  return checkedView(response.data);
}

export async function listStackRoutingTargets(
  stackId: string,
  signal?: AbortSignal,
): Promise<StackRoutingTarget[]> {
  const response = await fetchApi<{ targets?: StackRoutingTarget[] }>(
    `${routingPath(stackId)}/targets`,
    { signal },
  );
  return Array.isArray(response.data?.targets) ? response.data.targets : [];
}

export async function putStackRouting(
  stackId: string,
  request: PutStackRoutingRequest,
  options: StackRoutingMutationOptions = {},
): Promise<StackRoutingView> {
  const headers: Record<string, string> = {
    "Idempotency-Key":
      options.idempotencyKey ||
      newRoutingIdempotencyKey("add", stackId, request.domain),
  };
  if (options.expectedRevision !== undefined) {
    headers["If-Match"] = `"${options.expectedRevision}"`;
  }
  const body: PutStackRoutingRequest = {
    server_id: request.server_id,
    ...(request.lease_id ? { lease_id: request.lease_id } : {}),
    mode: request.mode ?? STACK_ROUTING_MODE_CUSTOM_DOMAIN,
    domain: request.domain,
    provenance: request.provenance,
    ...(request.expectations ? { expectations: request.expectations } : {}),
    ensure_rollout: request.ensure_rollout,
  };
  const response = await fetchApi<StackRoutingView>(routingPath(stackId), {
    method: "PUT",
    headers,
    body: JSON.stringify(body),
  });
  return checkedView(response.data);
}

export async function removeStackRoutingAdditionalDomain(
  stackId: string,
  domain: string,
  options: StackRoutingMutationOptions & { ensureRollout?: boolean } = {},
): Promise<StackRoutingView> {
  const headers: Record<string, string> = {
    "Idempotency-Key":
      options.idempotencyKey ||
      newRoutingIdempotencyKey("remove", stackId, domain),
  };
  if (options.expectedRevision !== undefined) {
    headers["If-Match"] = `"${options.expectedRevision}"`;
  }
  const ensureRollout = options.ensureRollout !== false;
  const response = await fetchApi<StackRoutingView>(
    `${routingPath(stackId)}/additional-domains/${encodeURIComponent(domain)}?ensure_rollout=${ensureRollout ? "true" : "false"}`,
    {
      method: "DELETE",
      headers,
    },
  );
  return checkedView(response.data);
}
