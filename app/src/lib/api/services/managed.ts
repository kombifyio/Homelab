import { fetchApi } from "../client";
import { SERVICE_LOCK_ACTIONS, type ManagedServiceAction } from "./types";

export interface AutomaticUpdateHold {
  claim_id: string;
  version: string;
  digest: string;
  /** `not_started`: the data could not be saved first, nothing was changed. */
  status: "rolled_back" | "rollback_failed" | "outcome_unknown" | "not_started";
}

function automaticHoldPath(serviceId: string): string {
  return `/api/v1/services/${encodeURIComponent(serviceId)}/automatic-update-holds`;
}

export async function getAutomaticUpdateHolds(
  serviceId: string,
): Promise<AutomaticUpdateHold[]> {
  const { data } = await fetchApi<AutomaticUpdateHold[]>(
    automaticHoldPath(serviceId),
    { cache: "no-store" },
  );
  if (!Array.isArray(data)) throw new Error("Missing update history");
  return data;
}

export async function releaseAutomaticUpdateHold(
  serviceId: string,
  hold: AutomaticUpdateHold,
): Promise<void> {
  const { data } = await fetchApi<{ released: boolean }>(
    `${automaticHoldPath(serviceId)}/release`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ claim_id: hold.claim_id, digest: hold.digest }),
    },
  );
  if (data?.released !== true) throw new Error("Unconfirmed hold release");
}

export interface ManagedServiceActionResponse {
  /** The durable job, or the action card's execution when action_card_id is set. */
  job_id: string;
  /** Set when a mutation (start, stop, restart, update, backup) runs as a governed RIL action card. */
  action_card_id?: string;
  service_id: string;
  action: ManagedServiceAction;
  status: string;
}

/** The public state of one governed RIL action card. */
export interface GovernedActionCard {
  id: string;
  status: string;
  action?: { primitive?: { id?: string } };
  execution_id?: string;
  error_code?: string;
  created_at: string;
  updated_at: string;
  /** The server has measured its services after it had finished this action. */
  server_reported?: boolean;
  /** What the server found out after the action had ended without a known result. */
  guard_outcome?: {
    state: "open" | "applied" | "not_applied" | "failed" | "unverified";
    reason?: string;
    settled_by?: "server" | "owner";
    settled_at?: string;
  };
  evidence?: {
    status?: string;
    summary_codes?: string[];
  };
}

/** Read one governed action card of the signed-in owner. */
export async function getGovernedActionCard(
  cardId: string,
): Promise<GovernedActionCard> {
  const response = await fetchApi<GovernedActionCard>(
    `/v1/ril/action-cards/${encodeURIComponent(cardId)}`,
  );
  return response.data;
}

export interface ManagedServiceLogEntry {
  timestamp: string;
  message: string;
}

export interface ManagedServiceLogsResponse {
  service_id: string;
  job_id?: string;
  status: "queued" | "running" | "completed" | "failed" | "empty" | string;
  entries: ManagedServiceLogEntry[];
  next_cursor?: string;
}

export interface ManagedServiceLogOptions {
  /** The service API contract deliberately bounds a single page to 200 rows. */
  limit?: number;
  cursor?: string;
}

const defaultServiceLogLimit = 100;
const maxServiceLogLimit = 200;

function normalizeServiceLogOptions(
  options: ManagedServiceLogOptions = {},
): Required<ManagedServiceLogOptions> {
  const limit = options.limit ?? defaultServiceLogLimit;
  if (!Number.isInteger(limit) || limit < 1 || limit > maxServiceLogLimit) {
    throw new RangeError(
      `Service log limit must be an integer between 1 and ${maxServiceLogLimit}`,
    );
  }
  return { limit, cursor: options.cursor?.trim() ?? "" };
}

/**
 * The release one application update moves to (update fact
 * `application_update`). The server re-checks it against a fresh fact: an
 * unchecked version needs the owner's acknowledgement, a security fix names
 * the advisory it closes.
 */
export interface ApplicationUpdateSelection {
  version: string;
  digest: string;
  acknowledge_untested?: boolean;
  advisory_id?: string;
}

/** Outcome of one application or database update, from its job result. */
export interface ApplicationUpdateOutcome {
  result:
    | "updated"
    | "rolled_back"
    | "rollback_failed"
    | "refused"
    | "finalized"
    | "finalize_failed"
    | string;
  reason_code?: string;
  prior?: { version: string; digest?: string };
  target?: { version: string; digest?: string };
  /** The release operation; the prior data is kept until it is closed. */
  operation_id?: string;
  operation_state?: string;
  /** A refused update names the operation that is still open. */
  open_operation_id?: string;
  /** What closes the operation: `accept_update`, `rollback_update`. */
  next_actions?: string[];
  component_ref?: string;
  database_product?: string;
  /** What the node found equal in the prior and the new database. */
  database_verification?: {
    databases?: number;
    tables?: number;
    rows?: number;
    summary?: string;
  };
}

export async function runManagedServiceAction(
  serviceId: string,
  action: ManagedServiceAction,
  expectedInventoryRevision: number,
  idempotencyKey: string,
  logOptions?: ManagedServiceLogOptions,
  update?: ApplicationUpdateSelection,
  operationId?: string,
): Promise<ManagedServiceActionResponse> {
  if (action === "logs") {
    // A log read is its own read operation, never a service action.
    const { limit, cursor } = normalizeServiceLogOptions(logOptions);
    const logsResponse = await fetchApi<ManagedServiceActionResponse>(
      `/api/v1/registry/services/${encodeURIComponent(serviceId)}/logs`,
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "Idempotency-Key": idempotencyKey,
        },
        body: JSON.stringify({
          expected_inventory_revision: expectedInventoryRevision,
          limit,
          ...(cursor ? { cursor } : {}),
        }),
      },
    );
    return logsResponse.data;
  }
  // The lock is not bound to a runtime observation - sending a revision would
  // claim a guarantee the endpoint does not make, and it rejects one. No
  // request carries an approval flag: every mutation is one governed action
  // card whose Decision the acting agent's equipment answers.
  const body: Record<string, unknown> = SERVICE_LOCK_ACTIONS.has(action)
    ? { action }
    : {
        action,
        expected_inventory_revision: expectedInventoryRevision,
      };
  if (action === "update" && update) {
    body.version = update.version;
    body.digest = update.digest;
    if (update.acknowledge_untested) body.acknowledge_untested = true;
    if (update.advisory_id) body.advisory_id = update.advisory_id;
  }
  if (operationId) body.operation_id = operationId;
  const response = await fetchApi<ManagedServiceActionResponse>(
    `/api/v1/registry/services/${encodeURIComponent(serviceId)}/actions`,
    {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "Idempotency-Key": idempotencyKey,
      },
      body: JSON.stringify(body),
    },
  );
  return response.data;
}

/**
 * Read the redacted, bounded log page produced by a completed `logs` action.
 * The backend owns log collection and redaction; the client only follows its
 * opaque cursor and never requests an unbounded transcript.
 */
export async function getManagedServiceLogs(
  serviceId: string,
  options?: ManagedServiceLogOptions,
): Promise<ManagedServiceLogsResponse> {
  const { limit, cursor } = normalizeServiceLogOptions(options);
  const query = new URLSearchParams({ limit: String(limit) });
  if (cursor) query.set("cursor", cursor);
  const response = await fetchApi<ManagedServiceLogsResponse>(
    `/api/v1/registry/services/${encodeURIComponent(serviceId)}/logs?${query.toString()}`,
  );
  return response.data;
}

export interface CuratedManagedAppEntry {
  app_key: string;
  display_name: string;
  status: string;
  note: string;
}

export interface ManagedMigrationEligibility {
  service_id: string;
  app_key: string;
  eligible_app: boolean;
  pool_enabled: boolean;
  eligible: boolean;
  block_code?: string;
  reason?: string;
  curated_supported_apps: CuratedManagedAppEntry[];
  target_kind: string;
}

export interface ManagedMigrationPlanStep {
  order: number;
  key: string;
  title: string;
  description: string;
  status: string;
}

export interface ManagedMigrationWorkloadReceipt {
  command_id: string;
  generation_id: string;
  node_id?: string;
  state: string;
  evidence_ref?: string;
}

export interface ManagedMigrationPlan {
  plan_id: string;
  idempotency_key: string;
  service_id: string;
  source_server_id?: string;
  app_key: string;
  target_kind: string;
  status: string;
  dry_run: boolean;
  owner_approved: boolean;
  managed_workload_command_id?: string;
  managed_workload?: ManagedMigrationWorkloadReceipt;
  steps: ManagedMigrationPlanStep[];
  created_at: string;
}

export interface PlanManagedMigrationOptions {
  ownerApproved: boolean;
  idempotencyKey: string;
  execute?: boolean;
}

export async function getManagedMigrationEligibility(
  serviceId: string,
): Promise<ManagedMigrationEligibility> {
  const response = await fetchApi<ManagedMigrationEligibility>(
    `/api/v1/services/${encodeURIComponent(serviceId)}/managed-migration/eligibility`,
  );
  return response.data;
}

export async function planManagedMigration(
  serviceId: string,
  options: PlanManagedMigrationOptions,
): Promise<ManagedMigrationPlan> {
  const body: Record<string, unknown> = {
    owner_approved: options.ownerApproved,
  };
  if (options.execute) {
    body.execute = true;
  }
  const response = await fetchApi<ManagedMigrationPlan>(
    `/api/v1/services/${encodeURIComponent(serviceId)}/managed-migration`,
    {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "Idempotency-Key": options.idempotencyKey,
      },
      body: JSON.stringify(body),
    },
  );
  return response.data;
}
