import { fetchApi } from "./client";

export interface HomelabOwnerActivation {
  status:
    | "pending"
    | "active"
    | "expired"
    | "failed"
    | "unavailable"
    | "not-bound"
    | "reenrollment-required";
  origin?: string;
  hub_url?: string;
  companion_link?: string;
  owner_key_fingerprint?: string;
  recovery_ready?: boolean;
  /** Absent while the installed StackKits does not report it. */
  recovery?: {
    /** What the owner can do here; absent when nothing is due or possible. */
    action?: "setup" | "write" | "acknowledge";
    acknowledged: boolean;
    verified: boolean;
    off_server_copy: boolean;
    /** The backups in another location still open with the key before this one. */
    copies_need_former_key?: boolean;
    /** The server that holds the recovery; absent when unknown. */
    server_id?: string;
  };
  owner_device_ready?: boolean;
  /** Absent when the server has no remote access of its own to report. */
  remote_reach?: "off" | "connected" | "disconnected" | "unknown";
  expires_at?: string;
  reason_code?: string;
}
export const householdApps = [
  "photos",
  "files",
  "media",
  "smart-home",
] as const;
export type HouseholdApp = (typeof householdApps)[number];

export interface HouseholdPlannedPerson {
  client_ref: string;
  name?: string;
  email?: string;
}
export interface HomelabIdentityStatus {
  owner: HomelabOwnerActivation;
  household: {
    members_incomplete?: boolean;
    planned_people?: HouseholdPlannedPerson[];
    members: {
      username: string;
      apps: string[] | null;
      all_apps?: boolean;
      email?: string;
      display_name?: string;
      status?: string;
    }[];
  };
}
export interface HomelabIdentityActivation extends HomelabOwnerActivation {
  activation_url?: string;
}
// These calls run a command on the server, which first finishes what it is doing:
// a passkey link took 47 seconds there, 23 of them behind two status reads. For
// recovery the server copies, encrypts and checks the identity databases, and
// Homelab answers after 95 seconds at the latest.
const serverCommandTimeoutMs = 105_000;
const identityPath = (deploymentId: string) =>
  `/api/v1/stacks/${encodeURIComponent(deploymentId)}/identity`;

async function identityRequest<T>(
  path: string,
  body?: unknown,
  timeoutMs = 45_000,
): Promise<T> {
  const response = await fetchApi<T>(path, {
    method: body === undefined ? "GET" : "POST",
    body: body === undefined ? undefined : JSON.stringify(body),
    timeoutMs,
  });
  return response.data;
}

export function getHomelabIdentity(deploymentId: string) {
  return identityRequest<HomelabIdentityStatus>(identityPath(deploymentId));
}
export async function activateHomelabOwner(deploymentId: string) {
  const result = await identityRequest<{ owner: HomelabIdentityActivation }>(
    `${identityPath(deploymentId)}/owner-activation`,
    { owner_approved: true },
    serverCommandTimeoutMs,
  );
  return result.owner;
}
/** The recovery key and code, readable only by the browser that asked. */
export interface RecoveryEnvelope {
  schema: string;
  algorithm: string;
  setup_id: string;
  ephemeral_key: string;
  nonce: string;
  ciphertext: string;
}
export async function setupHomelabRecovery(
  deploymentId: string,
  envelopeKey: string,
  attemptId: string,
) {
  const result = await identityRequest<{ envelope: RecoveryEnvelope }>(
    `${identityPath(deploymentId)}/recovery/setup`,
    {
      owner_approved: true,
      envelope_key: envelopeKey,
      attempt_id: attemptId,
    },
    serverCommandTimeoutMs,
  );
  return result.envelope;
}
export function acknowledgeHomelabRecovery(
  deploymentId: string,
  sealed?: { setupId: string; confirmation: string },
) {
  return identityRequest(
    `${identityPath(deploymentId)}/recovery/acknowledge`,
    {
      owner_approved: true,
      setup_id: sealed?.setupId,
      confirmation: sealed?.confirmation,
    },
    serverCommandTimeoutMs,
  );
}
export function writeHomelabRecoverySet(deploymentId: string) {
  return identityRequest(
    `${identityPath(deploymentId)}/recovery/set`,
    { owner_approved: true },
    serverCommandTimeoutMs,
  );
}
export async function inviteHomelabMember(
  deploymentId: string,
  person: HouseholdPlannedPerson & { username: string; apps: HouseholdApp[] },
) {
  const result = await identityRequest<{
    invitation: HomelabIdentityActivation & {
      username: string;
      client_ref: string;
      email: string;
      apps: HouseholdApp[];
    };
  }>(`${identityPath(deploymentId)}/household-invitations`, {
    client_ref: person.client_ref,
    username: person.username,
    email: person.email,
    display_name: person.name,
    apps: person.apps,
    owner_approved: true,
  }, serverCommandTimeoutMs);
  return result.invitation;
}

/** Enrollment material is transient and must stay on the verified identity origin. */
export function trustedIdentityActivationUrl(
  value: HomelabIdentityActivation,
): string | null {
  if (!value.activation_url || !value.origin || value.status !== "pending")
    return null;
  try {
    const target = new URL(value.activation_url);
    const origin = new URL(value.origin);
    if (
      target.protocol !== "https:" ||
      origin.protocol !== "https:" ||
      target.origin !== origin.origin ||
      target.username ||
      target.password
    )
      return null;
    return target.href;
  } catch {
    return null;
  }
}
