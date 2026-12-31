// Moves, backups, rollouts and configuration changes.
import type { IncomingMessage } from "node:http";
import { SERVERS, STACK } from "../move-look.js";
import { APPLICATIONS } from "./applications.js";
import { STOPPED_CHANGE } from "./operations.js";
import {
  CLOUD,
  DAY,
  HOME,
  HOUR,
  MINUTE,
  MOVED_COOKIE,
  ago,
  readBody,
  type Send,
  type ServerId,
} from "./shared.js";

export async function startMove(
  req: IncomingMessage,
  moved: Set<string>,
  send: Send,
) {
  const body = (await readBody(req)) as { workloads?: unknown } | null;
  const ref = Array.isArray(body?.workloads) ? body.workloads[0] : undefined;
  if (typeof ref !== "string" || !(ref in APPLICATIONS)) {
    return send(404, { error: { code: "not_found" } });
  }
  moved.add(ref);
  return send(
    202,
    {
      data: {
        job_id: `relocation-${ref}`,
        kit_deployment_id: STACK,
        operation: "workload_relocation",
        engine: "native",
        source_retained: true,
      },
    },
    {
      "Set-Cookie": `${MOVED_COOKIE}=${encodeURIComponent([...moved].join(","))}; Path=/; SameSite=Lax`,
    },
  );
}

/** Each server answers for its own copies: home has one, the cloud's failed. */
export async function readBackupStatus(req: IncomingMessage, send: Send) {
  const body = (await readBody(req)) as {
    operation?: unknown;
    agent_id?: unknown;
  } | null;
  const id = ([HOME, CLOUD] as const).find(
    (server) => SERVERS[server].agent === body?.agent_id,
  );
  if (!id || body?.operation !== "backup_status") {
    return send(404, { error: { code: "not_found" } });
  }
  return send(202, {
    data: {
      job_id: `backup-${id}`,
      kit_deployment_id: STACK,
      agent_id: SERVERS[id].agent,
      operation: "backup_status",
    },
  });
}

/**
 * What a restore brings back per kind of data: whole on this server, copied to
 * a drive, with a recovery key nobody has checked and a media library left out.
 */
const recoveryReceipts = () => {
  const latestBackup = {
    state: "current",
    at: ago(5 * HOUR),
    dueBy: ago(-19 * HOUR),
  };
  const never = { state: "never" };
  const tested = {
    state: "verified",
    anchorId: `sha256:${"a".repeat(64)}`,
    pointAt: ago(9 * DAY),
    verifiedAt: ago(9 * DAY),
    expiresAt: ago(-36 * DAY),
  };
  const kept = {
    retention: { keepDaily: 7, keepWeekly: 4, keepMonthly: 6, keepYearly: 1 },
    points: { daily: 7, weekly: 3, monthly: 1, yearly: 0, total: 11 },
  };
  const covered = (
    name: string,
    source: string,
    app: string,
    lastTested: object,
  ) => ({
    class: name,
    coverage: "included",
    sources: [{ name: source, kind: "volume", app, coverage: "snapshot" }],
    latestBackup,
    lastTested,
    ...kept,
    destinations: [
      {
        place: "this-server",
        sources: [source],
        state: "current",
        backupAt: ago(5 * HOUR),
        independence: "same-disk",
        keyAuthority: "this-server",
      },
      {
        place: "drive",
        sources: [source],
        state: "current",
        backupAt: ago(5 * HOUR),
        independence: "confirmed",
        keyAuthority: "owner-only",
      },
    ],
    hostLoss: { protected: false, reasons: ["owner-key-not-verified"] },
  });
  const nothing = {
    latestBackup: { state: "not-applicable" },
    lastTested: { state: "not-applicable" },
    hostLoss: { protected: false },
  };
  return {
    apiVersion: "stackkit.recovery-receipts/v1",
    observedAt: ago(MINUTE),
    checkpoint: { state: "complete" },
    ownerKey: { state: "not-verified" },
    classes: [
      covered("configuration", "homelab-settings", "Homelab", tested),
      covered("apps-and-databases", "paperless-data", "Paperless", tested),
      covered("files", "nextcloud-files", "Nextcloud", never),
      covered("photos", "immich-library", "Immich", never),
      { class: "videos", coverage: "not-present", ...nothing },
      {
        class: "owner-media",
        coverage: "excluded",
        sources: [
          {
            name: "jellyfin-media",
            kind: "owner-media",
            app: "Jellyfin",
            coverage: "excluded",
          },
        ],
        ...nothing,
      },
    ],
  };
};

export const backupStatusJob = (id: ServerId) => ({
  id: `backup-${id}`,
  type: "stackkit_lifecycle",
  state: "completed",
  stack_id: STACK,
  created_at: ago(MINUTE),
  updated_at: ago(MINUTE),
  result: {
    schema_version: "homelab.stackkit-lifecycle-result/v1",
    kit_deployment_id: STACK,
    agent_id: SERVERS[id].agent,
    operation: "backup_status",
    success: true,
    command_result: {
      schemaVersion: "stackkit.command-result/v1",
      command: "stackkit backup status",
      status: "success",
      data: {
        history: {
          recoveryPoints: [
            {
              evidenceId: `sha256:${(id === HOME ? "a" : "b").repeat(64)}`,
              recordedAt: ago(5 * HOUR),
              currentPlan: true,
              state: "recorded",
            },
          ],
        },
        offsite:
          id === HOME
            ? { state: "succeeded", time: ago(5 * HOUR) }
            : { state: "failed" },
        // The second server stands for one on an earlier release.
        ...(id === HOME ? { recoveryReceipts: recoveryReceipts() } : {}),
      },
    },
  },
});

export const PLAN_CHANGED_CARD = "look-card-plan-changed";

/** The approved restart the server refused: the homelab changed in between. */
export const planChangedCard = () => ({
  id: PLAN_CHANGED_CARD,
  status: "failed",
  execution_id: PLAN_CHANGED_CARD,
  created_at: ago(MINUTE),
  updated_at: ago(0),
  evidence: {
    status: "failed",
    summary_codes: ["service-restart-failed", "stackkit-restart-plan-changed"],
  },
});

/** A page opened with `?look=no-plan`: a signed-in account without a kombify plan. */
export function withoutPlan(req: IncomingMessage): boolean {
  return /[?&]look=no-plan(?:&|$)/.test(req.headers.referer ?? "");
}

/** A page opened with `?look=modern-unfinished`: its last change is unfinished. */
export function unfinishedLook(req: IncomingMessage): boolean {
  return /[?&]look=modern-unfinished(?:&|$)/.test(req.headers.referer ?? "");
}

/** The server's refusal of a new change while the last one is unfinished. */
export function unfinishedRefusal(send: Send) {
  return send(409, {
    success: false,
    error: {
      code: "conflict",
      message: "A change of this homelab is unfinished.",
      details: { reason_code: "modern_change_unfinished", retryable: false },
    },
  });
}

/**
 * The installed applications the remove and configure flows start from: one
 * workload that can be removed and whose public-registration switch can be
 * turned off, so both flows reach their submit. That switch comes the way an
 * earlier release describes a setting, the others with their full description.
 */
export function useCaseConfigurationView() {
  return {
    kit_deployment_id: STACK,
    expected_spec_hash: `sha256:${"a".repeat(64)}`,
    retained_removal_available: true,
    release_version: "look",
    use_cases: [
      {
        id: "photos",
        name: "Photos",
        workloads: [
          {
            workload_ref: "immich",
            alternative: "Immich",
            module_ref: "immich",
            profiles: {
              compute: { current: "auto", options: ["auto", "fast"] },
              storage: { current: "auto", options: ["auto"] },
              accelerator: { current: "none", options: ["none"] },
            },
            settings: [
              {
                key: "publicRegistration",
                type: "boolean",
                label: "Allow public registration",
                current: true,
              },
              {
                key: "time-zone",
                type: "string",
                label: "Time zone",
                help: "Dates, times and schedules in the app follow this time zone, for example Europe/Berlin.",
                current: "Europe/Berlin",
                default: "UTC",
                format: "time-zone",
              },
              {
                key: "log-level",
                type: "string",
                label: "Log detail",
                help: "How much the app writes to its log; choose more detail only while you look for a problem.",
                current: "info",
                default: "info",
                options: ["error", "warning", "info", "debug"],
                option_labels: { info: "Normal" },
              },
              {
                key: "parallel-jobs",
                type: "number",
                label: "Jobs at the same time",
                current: 4,
                default: 2,
                min: 1,
                max: 8,
                step: 1,
              },
              {
                key: "history-days",
                type: "number",
                label: "Keep past runs",
                current: 30,
                default: 30,
                min: 1,
                max: 365,
                step: 1,
                unit: "days",
              },
            ],
            secret_refs: [],
            eligible: true,
            removal_eligible: true,
          },
        ],
      },
    ],
  };
}

/** The retry of the stopped change starts a running rollout on the recorded servers. */
export async function retryRollout(req: IncomingMessage, send: Send) {
  await readBody(req);
  return send(202, {
    data: {
      job_id: "look-retry-running",
      kit_deployment_id: STACK,
      source_job_id: STOPPED_CHANGE.job_id,
      lease_id: "",
      server_id: HOME,
      idempotent_replay: false,
      provider_vm_create_requested: false,
    },
  });
}

export const BUSY_JOB = "look-server-busy";
export const CONFIGURE = new RegExp(
  `^/api/v1/stacks/${STACK}/use-cases/[^/]+/configure$`,
);

/** A changed setting whose first step finds the server at work on its backup. */
export async function configureWhileBusy(req: IncomingMessage, send: Send) {
  const body = (await readBody(req)) as { expected_spec_hash?: string } | null;
  return send(202, {
    data: {
      kit_deployment_id: STACK,
      run_id: BUSY_JOB,
      previous_spec_hash: body?.expected_spec_hash ?? "",
      spec_hash: "f".repeat(64),
      job_id: BUSY_JOB,
      job_ids: [BUSY_JOB],
      state: "provisioning",
    },
  });
}

export const busyJob = (stayedBusy: boolean) => ({
  id: BUSY_JOB,
  type: "stackkit_lifecycle",
  state: stayedBusy ? "failed" : "running",
  progress: 40,
  step: stayedBusy ? "server_stayed_busy" : "server_busy",
  message: stayedBusy
    ? "The server stayed busy, usually with its backup. The change did not start."
    : "The server is busy, usually with its backup. The change starts when that is done.",
  ...(stayedBusy
    ? {
        error:
          "the change did not start, try again later: the server is busy with other work, usually its backup",
      }
    : {}),
  stack_id: STACK,
  kit_deployment_id: STACK,
  created_at: ago(MINUTE),
  updated_at: ago(MINUTE),
});
