import {
  creationPath,
  creationReadPath,
  recheckPageAccount,
} from "#lib/auth/account-change.svelte.js";
/**
 * The separate approval for backing up a Home Assistant and trying the copy on
 * an isolated Container. The server decides whether it holds; this only reads
 * what is offered, and never counts an unclear answer as an approval.
 */
import {
  CSRF_INVALID_TOKEN_CODE,
  fetchApi,
  get,
  post,
} from "#lib/api/client.js";
import {
  homeChangeRefusalText,
  isCreationAccountChanged,
  parseApiError,
} from "#lib/api/errors.js";
import {
  isSessionRenewalPending,
  SESSION_RENEWAL_PENDING_CODE,
} from "#lib/auth/session-renewal.svelte.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

export interface BackupApproval {
  stack_id: string;
  binding_ref: string;
  address: string;
  container_id?: string;
  management: "observed" | "adopted" | "unclear";
  service_id?: string;
  adoption_id?: string;
  /** May name installations of another stack; never a link. */
  other_services?: string[];
  backup_agent: string;
  store: "assigned" | "stack";
  store_target: string;
  restore_target?: { binding_ref: string; container_id: string };
  rights: string[];
  decided_by: string;
  revision: number;
  approve_by: string;
  digest: string;
  decided_at?: string;
}

export interface BackupApprovalState {
  /** `file_grant`: kombify only observes, and the operator file allows it. */
  status: "file_grant" | "required" | "given";
  reason_code?: string;
  approval: BackupApproval;
}

/** One entry of the owner file. Its name alone can also fit a removed homelab. */
export interface HomeAssistantEntry {
  stack_id: string;
  binding_ref: string;
}

const notSent = new WeakSet<object>();

function markNotSent(cause: unknown): void {
  if (typeof cause === "object" && cause !== null) notSent.add(cause);
}

const entryEndpoint = (entry: HomeAssistantEntry, call: string) =>
  `/api/v1/home-assistant/instances/${encodeURIComponent(entry.binding_ref)}/${call}?stack_id=${encodeURIComponent(entry.stack_id)}`;

export const entryPath = (entry: HomeAssistantEntry, call: string) =>
  creationPath(entryEndpoint(entry, call), call === "backup-approval/withdraw");

export const entryReadPath = (entry: HomeAssistantEntry, call: string) =>
  creationReadPath(entryEndpoint(entry, call));

export async function readBackupApproval(
  entry: HomeAssistantEntry,
): Promise<BackupApprovalState> {
  const state = await get<BackupApprovalState>(
    await entryReadPath(entry, "backup-approval"),
  );
  await recheckPageAccount();
  return state;
}

export async function approveBackup(
  entry: HomeAssistantEntry,
  offer: BackupApproval,
): Promise<BackupApprovalState> {
  let path: string;
  try {
    await recheckPageAccount("decision");
    path = entryPath(entry, "backup-approval");
  } catch (cause) {
    markNotSent(cause);
    throw cause;
  }
  const { data } = await fetchApi<BackupApprovalState>(path, {
    method: "POST",
    once: true,
    body: JSON.stringify({
      digest: offer.digest,
      approve_by: offer.approve_by,
    }),
  });
  return data;
}

export async function withdrawBackupApproval(
  entry: HomeAssistantEntry,
): Promise<{ status?: string }> {
  let path: string;
  try {
    path = entryPath(entry, "backup-approval/withdraw");
  } catch (cause) {
    markNotSent(cause);
    throw cause;
  }
  return post<{ status?: string }>(path);
}

/** The server cannot prove which installation this is. */
export const SOURCE_UNCLEAR = "backup_source_unclear";

/** Only an answer to exactly the approved document confirms it. */
export const confirmsBackupApproval = (
  answer: BackupApprovalState | null | undefined,
  digest: string,
): boolean =>
  answer?.status === "given" &&
  answer.approval?.digest === digest &&
  Boolean(answer.approval.decided_at);

/**
 * Why this offer is shown and cannot be approved; null when a person can tell
 * exactly what they would approve.
 */
export function backupOfferBlocked(
  offer: BackupApproval,
  connection: HomeAssistantEntry,
  reason?: string,
): MessageKey | null {
  if (
    offer.stack_id !== connection.stack_id ||
    offer.binding_ref !== connection.binding_ref
  )
    return "ui.homeAssistantConnections.backup.incomplete";
  if (offer.management === "unclear")
    return "ui.homeAssistantConnections.backup.unclear";
  if (!offer.container_id)
    return "ui.homeAssistantConnections.backup.noContainer";
  if (reason === SOURCE_UNCLEAR)
    return "ui.homeAssistantConnections.backup.unclear";
  const restores = offer.rights?.includes("isolated_restore") ?? false;
  const target = offer.restore_target;
  const complete =
    (offer.management === "observed" ||
      (offer.management === "adopted" &&
        Boolean(offer.service_id && offer.adoption_id))) &&
    (offer.store === "assigned" || offer.store === "stack") &&
    Boolean(offer.backup_agent && offer.store_target && offer.digest) &&
    offer.rights?.includes("backup") &&
    offer.rights.every((right) => right in BACKUP_RIGHTS) &&
    restores === Boolean(target?.container_id && target.binding_ref) &&
    // An isolated restore never goes to the original.
    target?.container_id !== offer.container_id;
  return complete ? null : "ui.homeAssistantConnections.backup.incomplete";
}

export const BACKUP_RIGHTS: Record<string, MessageKey> = {
  backup: "ui.homeAssistantConnections.backup.right.backup",
  isolated_restore: "ui.homeAssistantConnections.backup.right.restore",
};

/** Approving ends at the server's time; an unreadable time counts as over. */
export const backupOfferExpired = (offer: BackupApproval, now: number) =>
  !(now <= Date.parse(offer.approve_by));

export interface BackupRefusal {
  text: string;
  /** This account has nothing to decide here. */
  closed: boolean;
  /** The request may still have taken effect. */
  uncertain: boolean;
}

const CODES: Record<string, MessageKey> = {
  backup_approval_changed: "ui.homeAssistantConnections.backup.changed",
  backup_approval_expired: "ui.homeAssistantConnections.backup.expired",
  backup_store_missing: "ui.homeAssistantConnections.backup.storeMissing",
  connection_detached: "ui.homeAssistantConnections.backup.reconnectFirst",
  ambiguous_binding: "ui.homeAssistantConnections.backup.ambiguous",
};

/** What a refused or unanswered request means for the person. */
export function backupRefusal(
  cause: unknown,
  fallback: MessageKey,
): BackupRefusal {
  const parsed = parseApiError(cause);
  const reason = (
    parsed.details as { reason_code?: unknown } | null | undefined
  )?.reason_code;
  if (isCreationAccountChanged(cause)) {
    return {
      text: tr("ui.homeAssistantMove.accountUnverified"),
      closed: true,
      uncertain: false,
    };
  }
  if (
    parsed.code === SESSION_RENEWAL_PENDING_CODE ||
    parsed.code === CSRF_INVALID_TOKEN_CODE ||
    isSessionRenewalPending(cause)
  ) {
    return {
      text: tr(
        fallback === "ui.homeAssistantConnections.backup.unconfirmed"
          ? "ui.homeAssistantMove.notTaken"
          : "sessionRenewal.pending",
      ),
      closed: false,
      uncertain: false,
    };
  }
  if (typeof cause === "object" && cause !== null && notSent.has(cause)) {
    return {
      text: tr("ui.homeAssistantMove.accountUnverified"),
      // An inconclusive recheck sent no new decision. An earlier approval
      // can still be outstanding, so leave withdrawal available.
      closed: parsed.isForbidden || parsed.isNotFound,
      uncertain: false,
    };
  }
  const known =
    reason === SOURCE_UNCLEAR
      ? "ui.homeAssistantConnections.backup.sourceUnconfirmed"
      : CODES[parsed.code ?? ""];
  if (parsed.isForbidden) {
    return {
      text:
        homeChangeRefusalText(cause) ??
        tr(
          reason === "household_decision_required"
            ? "ui.services.adoptionConsent.ownSignIn"
            : "ui.homeAssistantConnections.backup.refused",
        ),
      closed: true,
      uncertain: false,
    };
  }
  if (parsed.isNotFound)
    return {
      text: tr("ui.homeAssistantConnections.backup.gone"),
      closed: true,
      uncertain: false,
    };
  return {
    text: tr(known ?? fallback),
    closed: parsed.code === "ambiguous_binding",
    // Only a refusal the server names proves that nothing was approved. A rate
    // limit or an unknown answer does not, so withdrawing stays on offer.
    uncertain: !known,
  };
}
