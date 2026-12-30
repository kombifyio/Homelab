/**
 * The first setup of a server that already runs a Home Assistant: the server
 * refuses it and hands out what would change there; it starts only after the
 * household owner approved exactly that document with their own sign-in.
 */
import { fetchApi } from "#lib/api/client.js";
import { parseApiError } from "#lib/api/errors.js";
import {
  deployStack,
  retryStackRollout,
  type DeployStackFirstSetupRequest,
  type RetryStackRolloutRequest,
} from "#lib/api/stacks.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

export interface FirstSetupApproval {
  household_id: string;
  /** The owner's subject. Only their own sign-in can approve. */
  decided_by: string;
  stack_id: string;
  server_ids: string[];
  installations: {
    server_id: string;
    server_name?: string;
    app: string;
    name?: string;
    ref: string;
  }[];
  plan_digest: string;
  stackkits_release: string;
  /** `where` is the file or service the way back is about. */
  host_changes: { id: string; return: string; where?: string }[];
  unchanged: string[];
  /** Set when this document covers only the preparation of Docker. */
  container_runtime?: {
    server_id: string;
    observed_digest: string;
    changes: string[];
  }[];
  container_runtime_state?: {
    server_id: string;
    server_name?: string;
    state: string;
    other_workloads: Record<string, string>;
    /** How an earlier preparation ended that did not finish. */
    unfinished?: string;
  }[];
  approve_by: string;
  digest: string;
}

const REASONS: Record<string, MessageKey> = {
  first_setup_inventory_unverified: "firstSetup.reason.inventoryUnverified",
  first_setup_approval_required: "firstSetup.reason.approvalRequired",
  first_setup_approval_changed: "firstSetup.reason.approvalChanged",
  first_setup_approval_expired: "firstSetup.reason.approvalExpired",
  first_setup_approval_used: "firstSetup.reason.approvalUsed",
  first_setup_approval_unavailable: "firstSetup.reason.approvalUnavailable",
  first_setup_approval_withdrawn: "firstSetup.reason.approvalWithdrawn",
  first_setup_independent_access_unproven: "firstSetup.reason.accessUnproven",
  first_setup_started: "firstSetup.reason.started",
  first_setup_withdrawal_unconfirmed: "firstSetup.reason.withdrawalUnconfirmed",
  first_setup_container_runtime_approval_required:
    "firstSetup.reason.dockerApproval",
  first_setup_container_runtime_unknown: "firstSetup.reason.dockerUnknown",
  first_setup_container_runtime_unsupported:
    "firstSetup.reason.dockerUnsupported",
  first_setup_container_runtime_masked: "firstSetup.reason.dockerMasked",
  first_setup_container_runtime_busy: "firstSetup.reason.dockerBusy",
  first_setup_container_runtime_not_started:
    "firstSetup.reason.dockerNotStarted",
  first_setup_container_runtime_failed: "firstSetup.reason.dockerFailed",
  first_setup_package_manager_interrupted:
    "firstSetup.reason.packagesInterrupted",
  first_setup_server_contents_changed: "firstSetup.reason.contentsChanged",
  first_setup_server_contents_unread: "firstSetup.reason.contentsUnread",
  first_setup_server_reconnect_required: "firstSetup.reason.serverReconnect",
  first_setup_server_tools_pending: "firstSetup.reason.toolsPending",
  household_decision_required: "ui.services.adoptionConsent.ownSignIn",
};

/** What a refused first setup means for the person, "" for anything else. */
export function firstSetupReasonText(reason: unknown): string {
  const key = typeof reason === "string" ? REASONS[reason] : undefined;
  return key ? tr(key) : "";
}

/** What the refused job did to the server. Only "no" says nothing changed. */
export function firstSetupChangedText(changed: string): string {
  if (changed === "no") return tr("firstSetup.nothingChanged");
  return tr(
    changed === "yes"
      ? "firstSetup.dockerChanged"
      : "firstSetup.dockerUncertain",
  );
}

/** What the preparation of Docker added to one server, as its receipt says. */
export interface DockerReceiptView {
  key: string;
  sentence: string;
  added: string[];
}

/**
 * The receipts of a job that prepared Docker, by server. Where one is missing
 * although the server may have changed, that is said instead: only `changed`
 * "no" stays silent, and an empty receipt never reads as "nothing changed".
 */
export function dockerReceiptViews(
  receipts: unknown,
  refused: boolean,
  changed: string,
  names: Record<string, string>,
): DockerReceiptView[] {
  const list = (value: unknown) =>
    Array.isArray(value)
      ? value.filter((entry): entry is string => typeof entry === "string")
      : [];
  const views = Object.entries(
    (receipts ?? {}) as Record<string, Record<string, unknown> | null>,
  ).map(([id, receipt]) => {
    const added = [
      ...new Set([
        ...list(receipt?.packages_added),
        ...list(receipt?.files_added),
      ]),
    ];
    return {
      key: id,
      added,
      sentence: tr(
        added.length ? "firstSetup.receipt.added" : "firstSetup.receipt.empty",
        { server: names[id] || id },
      ),
    };
  });
  if (refused && changed !== "no" && (changed !== "yes" || views.length === 0))
    views.push({
      key: "",
      added: [],
      sentence: tr("firstSetup.receipt.missing"),
    });
  return views;
}

/** The server asks for the first time; nothing given before was refused. */
const FIRST_QUESTIONS = [
  "first_setup_approval_required",
  "first_setup_container_runtime_approval_required",
];

const detailsOf = (cause: unknown) =>
  (parseApiError(cause).details ?? {}) as {
    reason_code?: unknown;
    approval?: FirstSetupApproval;
  };

/**
 * What each server of the document is called there. Two servers can share a
 * name; those are told apart by their id.
 */
export function firstSetupServerNames(
  approval: Pick<
    FirstSetupApproval,
    "server_ids" | "installations" | "container_runtime_state"
  >,
): Record<string, string> {
  const names = new Map(approval.server_ids.map((id) => [id, id]));
  for (const { server_id, server_name } of [
    ...(approval.installations ?? []),
    ...(approval.container_runtime_state ?? []),
  ])
    names.set(server_id, server_name || server_id);
  const key = (value: string) => value.trim().toLowerCase();
  const all = [...names.values()].map(key);
  return Object.fromEntries(
    [...names].map(([id, name]) => [
      id,
      all.filter((other) => other === key(name)).length > 1
        ? `${name} (${id})`
        : name,
    ]),
  );
}

/** Run by the owner on the server, in an SSH session of their own. */
export const confirmAccessCommand = (approval: FirstSetupApproval) =>
  `sudo /app/.stackkit/bin/stackkit host security confirm-access --approval ${approval.digest}`;

interface OpenApproval {
  approval: FirstSetupApproval;
  /** Why the document is shown again, "" the first time. */
  notice: string;
  settle: (approved: boolean) => void;
}

class FirstSetupState {
  open = $state.raw<OpenApproval | null>(null);
  /** The approved setup that may still be taken back from this page. */
  started = $state.raw<{ stackId: string; jobId: string } | null>(null);
}
export const firstSetup = new FirstSetupState();

function askApproval(
  approval: FirstSetupApproval,
  notice: string,
): Promise<boolean> {
  firstSetup.open?.settle(false);
  return new Promise((resolve) => {
    firstSetup.open = {
      approval,
      notice,
      settle: (approved) => {
        firstSetup.open = null;
        resolve(approved);
      },
    };
  });
}

/**
 * Starts a setup. Where the server asks for the approval, the person reads and
 * decides it here; a document that changed meanwhile is shown again.
 */
async function withFirstSetupApproval<Accepted extends { job_id?: string }>(
  stackId: string,
  start: (answer?: DeployStackFirstSetupRequest) => Promise<Accepted>,
): Promise<Accepted> {
  let approval: FirstSetupApproval | undefined;
  for (;;) {
    try {
      const response = await start(
        approval && {
          first_setup_approval: {
            digest: approval.digest,
            approve_by: approval.approve_by,
          },
        },
      );
      firstSetup.started =
        approval && response.job_id
          ? { stackId, jobId: response.job_id }
          : null;
      return response;
    } catch (cause) {
      const details = detailsOf(cause);
      const text = firstSetupReasonText(details.reason_code);
      if (!text) throw cause;
      if (!details.approval) throw new Error(text, { cause });
      const again =
        approval || !FIRST_QUESTIONS.includes(String(details.reason_code));
      if (!(await askApproval(details.approval, again ? text : "")))
        throw new Error(tr("firstSetup.notApproved"), { cause });
      approval = details.approval;
    }
  }
}

export const deployWithFirstSetupApproval = (
  stackId: string,
  idempotencyKey?: string,
) =>
  withFirstSetupApproval(stackId, (answer) =>
    deployStack(stackId, idempotencyKey, answer),
  );

export const retryRolloutWithFirstSetupApproval = (
  stackId: string,
  request: RetryStackRolloutRequest,
) =>
  withFirstSetupApproval(stackId, (answer) =>
    retryStackRollout(stackId, { ...request, ...answer }),
  );

/** Takes the approval back; throws a text for the person when it cannot. */
export async function withdrawFirstSetup(
  stackId: string,
  jobId: string,
): Promise<void> {
  try {
    await fetchApi(
      `/api/v1/stacks/${encodeURIComponent(stackId)}/jobs/${encodeURIComponent(jobId)}/withdraw-first-setup`,
      { method: "POST" },
    );
  } catch (cause) {
    const reason = detailsOf(cause).reason_code;
    if (reason === "first_setup_started") firstSetup.started = null;
    throw new Error(
      firstSetupReasonText(reason) ||
        tr("firstSetup.reason.withdrawalUnconfirmed"),
      { cause },
    );
  }
  firstSetup.started = null;
}
