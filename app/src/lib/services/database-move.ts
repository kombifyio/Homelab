/**
 * The guided move of an application's database or cache to another version.
 *
 * It is the versioned update of the database component: the node keeps the
 * prior data until the owner accepts the new version or returns to the old
 * one, so an open move is read back from the recorded jobs and survives a
 * reload of the page.
 */
import type { JobDetail } from "../api/jobs";
import type {
  ApplicationUpdateOutcome,
  ApplicationUpdateSelection,
  ApplicationVersionOffer,
  CanonicalService,
  DatabaseVersionFact,
  ManagedServiceAction,
} from "../api/services";
import { confirmInApp } from "../dialogs/in-app-dialog";
import { formatNumber, tr, type MessageKey } from "../i18n.svelte";
import { homeChangeStopped } from "../support/plan";
import { recommendationText } from "../service-card-adapter";
import {
  applicationUpdateOutcome,
  applicationUpdateOutcomeText,
  isActionTerminal,
  type ServiceActionTracker,
  type TrackedServiceAction,
} from "./service-action-tracker.svelte";

/** Every database or cache of an application, with its component. */
export function applicationDatabases(
  components: readonly CanonicalService[],
): { component: CanonicalService; database: DatabaseVersionFact }[] {
  return components.flatMap((component) =>
    component.version?.database
      ? [{ component, database: component.version.database }]
      : [],
  );
}

/** The version without the image variant: `18.7-alpine` reads as `18.7`. */
export function databaseVersion(tag: string | undefined): string {
  return tag?.split("-")[0] || tr("ui.serviceCards.versionUnknown");
}

/** Whether a tracked action of a component is its database move or closes one. */
export function isDatabaseMove(
  component: Pick<CanonicalService, "version"> | undefined,
  job: Pick<TrackedServiceAction, "action" | "update">,
): boolean {
  if (!component?.version?.database?.guided_move) return false;
  return (
    job.action === "accept_update" ||
    job.action === "rollback_update" ||
    (job.action === "update" && job.update !== undefined)
  );
}

/** One recorded job of a database component's moves. */
export interface RecordedDatabaseMove {
  job: JobDetail;
  action: ManagedServiceAction;
  update?: ApplicationUpdateSelection;
  outcome?: ApplicationUpdateOutcome;
}

/** The recorded moves of one component, newest first. */
export function recordedDatabaseMoves(
  jobs: readonly JobDetail[],
  serviceId: string,
): RecordedDatabaseMove[] {
  return [...jobs]
    .sort((left, right) => right.created_at.localeCompare(left.created_at))
    .flatMap((job) => {
      const result = typeof job.result === "object" ? job.result : undefined;
      const receipt = result?.service_action_receipt as
        | Record<string, unknown>
        | undefined;
      if (
        receipt?.service_id !== serviceId ||
        receipt.action !== "application_update"
      ) {
        return [];
      }
      const action = recordedUpdateAction(receipt);
      return [
        {
          job,
          action,
          update:
            action === "update"
              ? {
                  version: String(receipt.version ?? ""),
                  digest: String(receipt.digest ?? ""),
                }
              : undefined,
          outcome: applicationUpdateOutcome(job.result),
        },
      ];
    });
}

/** The action a recorded application or database update ran as. */
export function recordedUpdateAction(
  receipt: Record<string, unknown>,
): ManagedServiceAction {
  switch (receipt.release_step) {
    case "finalize":
      return "accept_update";
    case "rollback":
      return "rollback_update";
    default:
      return "update";
  }
}

export interface OpenDatabaseMove {
  operationId: string;
  outcome: ApplicationUpdateOutcome;
}

/**
 * The move that still waits for the owner, from its outcomes, newest first.
 * An operation is closed once a newer outcome removed the prior data or
 * returned to it.
 */
export function openDatabaseMove(
  outcomes: readonly (ApplicationUpdateOutcome | undefined)[],
): OpenDatabaseMove | undefined {
  const closed = new Set<string>();
  for (const outcome of outcomes) {
    const operationId = outcome?.operation_id || outcome?.open_operation_id;
    if (!outcome || !operationId || closed.has(operationId)) continue;
    if (outcome.result === "finalized" || outcome.result === "rolled_back") {
      closed.add(operationId);
    } else if (outcome.next_actions?.length) {
      return { operationId, outcome };
    }
  }
  return undefined;
}

/**
 * Another PostgreSQL major or MariaDB series does not open the prior data, so
 * the node exports, imports and compares it. Every other version starts on it.
 */
function copiesData(database: DatabaseVersionFact, to: string): boolean {
  const parts = { postgresql: 1, mariadb: 2 }[database.product ?? ""];
  if (!parts) return false;
  const line = (version: string) =>
    databaseVersion(version).split(".").slice(0, parts).join(".");
  return line(database.current) !== line(to);
}

/** Owner approval, then the move. Its result is read from the tracker. */
export async function runDatabaseMove(
  tracker: ServiceActionTracker,
  component: CanonicalService,
  app: string,
  offer: ApplicationVersionOffer,
): Promise<void> {
  const database = component.version?.database;
  if (!database || !offer.digest) return;
  const version = databaseVersion(offer.version);
  const title = tr("ui.serviceDetail.database.confirmTitle", {
    name: database.name,
    version,
  });
  // The version that fixes a known vulnerability needs no plan.
  if (
    component.version?.security_fix?.version !== offer.version &&
    (await homeChangeStopped(title))
  )
    return;
  const wait = offer.recommendation?.verdict !== "recommended";
  const opinion = recommendationText(offer.recommendation);
  const explanation = tr(
    copiesData(database, offer.version)
      ? "ui.serviceDetail.database.confirmCopy"
      : "ui.serviceDetail.database.confirmStart",
    { app, from: `${database.name} ${databaseVersion(database.current)}` },
  );
  const approved = await confirmInApp({
    title,
    message: wait && opinion ? `${opinion}\n\n${explanation}` : explanation,
    confirmText: tr("ui.serviceDetail.database.switchTo", { version }),
    tone: wait ? "warning" : "primary",
  });
  if (!approved) return;
  await tracker.run(component, "update", undefined, {
    version: offer.version,
    digest: offer.digest,
  });
}

/** Keep the new version: the node removes the data it retained. */
export async function acceptDatabaseMove(
  tracker: ServiceActionTracker,
  component: CanonicalService,
  open: OpenDatabaseMove,
): Promise<void> {
  await tracker.run(
    component,
    "accept_update",
    undefined,
    undefined,
    open.operationId,
  );
}

/** Return to the prior version and data; a failed return only tries again. */
export async function returnDatabaseMove(
  tracker: ServiceActionTracker,
  component: CanonicalService,
  app: string,
  open: OpenDatabaseMove,
): Promise<void> {
  if (open.outcome.result !== "rollback_failed") {
    const approved = await confirmInApp({
      title: tr("ui.serviceDetail.database.returnTitle"),
      message: tr("ui.serviceDetail.database.returnMessage", { app }),
      confirmText: tr("ui.services.action.rollback_update"),
      tone: "danger",
    });
    if (!approved) return;
  }
  await tracker.run(
    component,
    "rollback_update",
    undefined,
    undefined,
    open.operationId,
  );
}

/** What runs right now, for a move that has not ended. */
export function databaseMoveProgress(job: TrackedServiceAction): string {
  switch (job.action) {
    case "accept_update":
      return tr("ui.serviceDetail.database.accepting");
    case "rollback_update":
      return tr("ui.serviceDetail.database.returning");
    default:
      return tr("ui.serviceDetail.database.switching", {
        version: databaseVersion(job.update?.version),
      });
  }
}

export interface DatabaseMoveResult {
  tone: "neutral" | "warning" | "error";
  lines: string[];
}

const REASONS: Record<string, MessageKey> = {
  database_export_failed: "ui.serviceDetail.database.reasonCopy",
  database_import_failed: "ui.serviceDetail.database.reasonCopy",
  database_verify_mismatch: "ui.serviceDetail.database.reasonDiffers",
  image_unavailable: "ui.serviceDetail.database.reasonImage",
  guard_update_required: "ui.serviceDetail.database.reasonGuard",
  release_operation_open: "ui.serviceDetail.database.reasonOpen",
  stackkits_release_too_old: "ui.services.actionFailure.homeTooOld",
};

/** What a finished move came to, in plain words. */
export function databaseMoveResult(
  outcome: ApplicationUpdateOutcome,
  context: { name: string; app: string; job?: TrackedServiceAction },
): DatabaseMoveResult {
  const { name, app, job } = context;
  const to = databaseVersion(outcome.target?.version || job?.update?.version);
  const from = databaseVersion(outcome.prior?.version);
  const key = REASONS[outcome.reason_code ?? ""];
  const reason = key ? [tr(key)] : [];
  switch (outcome.result) {
    case "updated": {
      const checked = outcome.database_verification;
      return {
        tone: "neutral",
        lines: [
          tr("ui.serviceDetail.database.switched", { name, version: to }),
          ...(checked?.tables !== undefined && checked.rows !== undefined
            ? [
                tr("ui.serviceDetail.database.compared", {
                  tables: formatNumber(checked.tables),
                  rows: formatNumber(checked.rows),
                }),
              ]
            : []),
          tr("ui.serviceDetail.database.kept"),
        ],
      };
    }
    case "rolled_back":
      return job?.action === "rollback_update"
        ? {
            tone: "neutral",
            lines: [
              tr("ui.serviceDetail.database.returned", { name, version: from }),
            ],
          }
        : {
            tone: "warning",
            lines: [
              tr("ui.serviceDetail.database.switchFailed", {
                name,
                from,
                to,
              }),
              ...reason,
            ],
          };
    case "rollback_failed":
      return {
        tone: "error",
        lines: [
          tr("ui.serviceDetail.database.returnFailed", { app, version: from }),
        ],
      };
    case "refused":
      return {
        tone: "warning",
        lines: [
          tr("ui.serviceDetail.database.refused"),
          ...(reason.length
            ? reason
            : [tr("ui.serviceDetail.database.reasonOther")]),
        ],
      };
    default:
      return {
        tone: outcome.result === "finalized" ? "neutral" : "error",
        lines: [
          applicationUpdateOutcomeText(outcome, {
            version: to,
            digest: "",
          }),
        ],
      };
  }
}

/** The move of a component that has not ended yet, from its recorded jobs. */
export function runningDatabaseMove(
  moves: readonly RecordedDatabaseMove[],
): RecordedDatabaseMove | undefined {
  const newest = moves[0];
  return newest && !isActionTerminal(newest.job.state) ? newest : undefined;
}
