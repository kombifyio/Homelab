/**
 * Operation of an app StackKits runs as an own application (adopted with
 * Stack it or created on the server): its profile, status, logs, backup, and the reviewed mutations. Every mutation
 * is a dry run first; the owner approves exactly that review, and Homelab
 * issues the own-application.lifecycle capability for it. A tag update is
 * never checked by kombify and says so. Messages come from structured
 * outcome and reason codes only.
 */
import {
  executeOwnApplicationOperation,
  readOwnApplicationOperation,
  setOwnApplicationProfile,
  startOwnApplicationOperation,
  type CanonicalService,
  type OwnApplicationAction,
  type OwnApplicationAnswer,
  type OwnApplicationExecuteAction,
  type OwnApplicationJob,
  type OwnApplicationOperationRequest,
  type OwnApplicationProfile,
} from "../api/services";
import { ApiRequestError } from "../api/client";
import { homeChangeRefusalText } from "../api/errors";
import { homeChangeStopped } from "../support/plan";
import { getJob } from "../api/jobs";
import {
  confirmInApp,
  noticeInApp,
  promptInApp,
} from "../dialogs/in-app-dialog";
import { isMessageKey, tr, type MessageKey } from "../i18n.svelte";
import { isHomeAssistantService } from "./home-assistant";
import { byteSize } from "./stack-it-plan";

/** Own-application actions a card or the detail page offers. */
export function ownApplicationActions(
  service: Pick<CanonicalService, "own_application">,
): OwnApplicationAction[] {
  return service.own_application?.actions ?? [];
}

export function ownApplicationGrants(
  service: Pick<CanonicalService, "own_application">,
  action: OwnApplicationAction,
): boolean {
  return ownApplicationActions(service).includes(action);
}

const KNOWN_REASON_KEYS: Record<string, MessageKey> = {
  tag_not_versioned: "ui.ownApp.reason.tag_not_versioned",
  variant_change: "ui.ownApp.reason.variant_change",
  not_newer: "ui.ownApp.reason.not_newer",
  resolve_failed: "ui.ownApp.reason.resolve_failed",
  tag_moved: "ui.ownApp.reason.tag_moved",
  checkpoint_failed: "ui.ownApp.reason.checkpoint_failed",
  checkpoint_space_insufficient:
    "ui.ownApp.reason.checkpoint_space_insufficient",
  checkpoint_unrestored: "ui.ownApp.reason.checkpoint_unrestored",
  checkpoint_in_flight: "ui.ownApp.reason.checkpoint_in_flight",
  project_unsupported: "ui.ownApp.reason.project_unsupported",
  service_unknown: "ui.ownApp.reason.service_unknown",
  // Only a server older than this page does not hear which part is meant.
  service_required: "ui.ownApp.unavailable.own_application_release_unavailable",
  operation_pending: "ui.ownApp.reason.operation_pending",
  application_not_found: "ui.ownApp.reason.application_not_found",
  verify_failed: "ui.ownApp.reason.verify_failed",
  action_refused: "ui.ownApp.reason.action_refused",
  service_locked: "ui.ownApp.reason.service_locked",
  own_application_review_mismatch:
    "ui.ownApp.reason.own_application_review_mismatch",
  node_outcome_unknown: "ui.ownApp.reason.node_outcome_unknown",
  own_application_removed: "ui.ownApp.reason.own_application_removed",
  disk_insufficient: "ui.ownApp.reason.disk_insufficient",
  image_import_failed: "ui.ownApp.reason.image_import_failed",
  image_unsupported: "ui.ownApp.reason.image_unsupported",
  host_protection_unavailable:
    "ui.ownApp.reason.host_protection_unavailable",
};

/** One localized line for a refused or failed step, by reason code. */
export function ownApplicationReason(code?: string): string {
  if (!code) return tr("ui.ownApp.reason.other");
  if (code === "own_application_review_expired") {
    return tr("ui.ownApp.reason.own_application_review_mismatch");
  }
  if (
    code.startsWith("advanced_capability_") ||
    code === "own_application_capability_unavailable"
  ) {
    return tr("ui.ownApp.reason.capability");
  }
  if (code.startsWith("own_application_") && code.endsWith("_unavailable")) {
    const key = `ui.ownApp.unavailable.${code}`;
    if (isMessageKey(key)) return tr(key);
  }
  return tr(KNOWN_REASON_KEYS[code] ?? "ui.ownApp.reason.other");
}

function requestError(error: unknown): string {
  const refused = homeChangeRefusalText(error);
  if (refused) return refused;
  if (error instanceof ApiRequestError) {
    const details = error.details as { reason_code?: unknown } | undefined;
    if (typeof details?.reason_code === "string") {
      return ownApplicationReason(details.reason_code);
    }
    if (error.status === 409)
      return tr("ui.ownApp.reason.own_application_review_mismatch");
  }
  return tr("ui.ownApp.reason.other");
}

async function settle(
  service: CanonicalService,
  jobId: string,
): Promise<OwnApplicationJob> {
  for (;;) {
    const job = await getJob(jobId);
    if (!["pending", "queued", "running", "waiting"].includes(job.state)) break;
    await new Promise((resolve) => setTimeout(resolve, 1500));
  }
  return readOwnApplicationOperation(service.id, jobId);
}

async function run(
  service: CanonicalService,
  request: OwnApplicationOperationRequest,
): Promise<OwnApplicationJob> {
  const started = await startOwnApplicationOperation(
    service,
    request,
    crypto.randomUUID(),
  );
  return settle(service, started.job_id || "");
}

async function execute(
  service: CanonicalService,
  review: OwnApplicationJob,
  action: OwnApplicationExecuteAction,
): Promise<OwnApplicationJob> {
  const started = await executeOwnApplicationOperation(
    service,
    review.job_id,
    action,
    review.result?.review_digest ?? "",
    crypto.randomUUID(),
  );
  return settle(service, started.job_id || "");
}

function appName(service: CanonicalService): string {
  return (
    service.own_application?.profile?.display_name ||
    service.own_application?.name ||
    service.name
  );
}

/**
 * One component for every own application among these: the container people
 * open speaks for all containers of its project.
 */
export function ownApplicationComponents(
  components: readonly CanonicalService[],
): CanonicalService[] {
  const found = new Map<string, CanonicalService>();
  for (const component of components) {
    const own = component.own_application;
    if (!own) continue;
    const entry =
      Boolean(own.status?.entry_service) &&
      own.status?.entry_service === component.runtime_identity?.service;
    if (entry || !found.has(own.project_ref)) {
      found.set(own.project_ref, component);
    }
  }
  return [...found.values()];
}

/** The published image this container of an own application runs. */
export function ownApplicationImage(
  service: Pick<CanonicalService, "own_application" | "runtime_identity">,
): string {
  const status = service.own_application?.status;
  return (
    status?.source_images?.[service.runtime_identity?.service ?? ""] ??
    status?.image ??
    ""
  );
}

/** The containers of an own application that has several, by name. */
export function ownApplicationParts(
  components: readonly CanonicalService[],
): { name: string; component: CanonicalService }[] {
  const parts = components.flatMap((component) => {
    const images = component.own_application?.status?.source_images ?? {};
    const name = component.runtime_identity?.service ?? "";
    return images[name] && Object.keys(images).length > 1
      ? [{ name, component }]
      : [];
  });
  return parts.sort((a, b) => a.name.localeCompare(b.name));
}

/** What an update is about: the application, or the one container of several. */
function updatedName(service: CanonicalService): string {
  const [part] = ownApplicationParts([service]);
  // Isolated: container names are left-to-right in every language.
  return part
    ? `${appName(service)} (\u2068${part.name}\u2069)`
    : appName(service);
}

/** The localized outcome of a finished execution, or its refusal. */
export function ownApplicationOutcome(
  service: CanonicalService,
  job: OwnApplicationJob,
  step: string,
): { ok: boolean; message: string } {
  const answer: OwnApplicationAnswer = job.result ?? {};
  const name = appName(service);
  const homeAssistant = isHomeAssistantService(service);
  switch (answer.outcome) {
    case "started":
    case "stopped":
    case "restarted":
    case "removed":
    case "discarded":
    case "backed_up":
    case "observed":
      return {
        ok: true,
        message: tr(`ui.ownApp.outcome.${answer.outcome}`, { name }),
      };
    case "updated": {
      const to = answer.target?.version || answer.target?.image || "";
      return {
        ok: true,
        message: homeAssistant
          ? tr("ui.ownApp.outcome.updatedHomeAssistantVerify", { name, to })
          : tr("ui.ownApp.outcome.updated", { name: updatedName(service), to }),
      };
    }
    case "rolled_back":
      return step === "update"
        ? {
            ok: false,
            message: homeAssistant
              ? tr("ui.ownApp.outcome.updateRolledBackHomeAssistantVerify", {
                  name,
                })
              : tr("ui.ownApp.outcome.update_rolled_back"),
          }
        : {
            ok: true,
            message: homeAssistant
              ? tr("ui.ownApp.outcome.rolledBackHomeAssistantVerify", { name })
              : tr("ui.ownApp.outcome.rolled_back", { name }),
          };
    case "rollback_failed":
      return { ok: false, message: tr("ui.ownApp.outcome.rollback_failed") };
    case "unresolved":
      return { ok: false, message: tr("ui.ownApp.outcome.unresolved") };
    default:
      return { ok: false, message: ownApplicationReason(answer.reason_code) };
  }
}

const WITHOUT_PLAN = new Set([
  "rollback",
  "checkpoint-rollback",
  "checkpoint-discard",
]);

async function reviewAndApprove(
  service: CanonicalService,
  request: OwnApplicationOperationRequest,
  confirm: (review: OwnApplicationAnswer) => Promise<boolean>,
  step: string,
): Promise<string | null> {
  // Said before the review, not after the approval. Going back to the version
  // or the data before an update, and closing that way back, needs no plan.
  if (!WITHOUT_PLAN.has(step) && (await homeChangeStopped(appName(service))))
    return null;
  const review = await run(service, request);
  if (review.result?.outcome !== "reviewed" || !review.result.review_digest) {
    return ownApplicationReason(review.result?.reason_code);
  }
  if (!(await confirm(review.result))) return null;
  const done = await execute(
    service,
    review,
    step.replaceAll("-", "_") as OwnApplicationExecuteAction,
  );
  const outcome = ownApplicationOutcome(service, done, step);
  await noticeInApp({ title: appName(service), message: outcome.message });
  return outcome.ok ? null : outcome.message;
}

function actionTitle(action: string, name: string): string {
  const key = `ui.services.action.${action}`;
  const label = isMessageKey(key) ? tr(key) : action;
  return tr("ui.ownApp.confirm.title", { action: label, name });
}

/**
 * Start, stop, restart or roll back the image: review, one approval of exactly
 * that review, execution. Returns a failure message or null.
 */
export async function runOwnApplicationPower(
  service: CanonicalService,
  action: "start" | "stop" | "restart" | "rollback",
): Promise<string | null> {
  const name = appName(service);
  try {
    return await reviewAndApprove(
      service,
      { operation: "review", action },
      () =>
        confirmInApp({
          title: actionTitle(action, name),
          message: tr(`ui.ownApp.confirm.${action}`, { name }),
          confirmText: tr("ui.ownApp.approve"),
          tone:
            action === "stop" || action === "rollback" ? "warning" : "primary",
        }),
      action,
    );
  } catch (error) {
    return requestError(error);
  }
}

/**
 * Remove the stacked own application after a reviewed dry run and explicit
 * owner confirmation. Its named data volume is retained in backup.
 */
export async function runOwnApplicationRemove(
  service: CanonicalService,
): Promise<string | null> {
  const name = appName(service);
  try {
    return await reviewAndApprove(
      service,
      { operation: "review", action: "remove" },
      () =>
        confirmInApp({
          title: tr("ui.ownApp.remove.title", { name }),
          message: tr("ui.ownApp.confirm.remove", { name }),
          confirmText: tr("ui.ownApp.remove.confirm"),
          tone: "danger",
        }),
      "remove",
    );
  } catch (error) {
    return requestError(error);
  }
}

/**
 * Update to a newer version tag of the app's own image. kombify never checks
 * an own application's image: the approval says so. A running version
 * kombify cannot compare (current_version_unknown) or another major version
 * (major_change) is reviewed again with allow_major only when the owner asks.
 */
export async function runOwnApplicationUpdate(
  service: CanonicalService,
): Promise<string | null> {
  const name = updatedName(service);
  const image = ownApplicationImage(service);
  try {
    // The version that fixes a known vulnerability needs no plan; the server
    // looks at the version that is entered below.
    if (
      !service.version?.security_fix &&
      (await homeChangeStopped(tr("ui.ownApp.update.title", { name })))
    )
      return null;
    const tag = (
      await promptInApp({
        title: tr("ui.ownApp.update.title", { name }),
        message: tr("ui.ownApp.update.prompt", { name, image: image || "?" }),
        inputLabel: tr("ui.ownApp.update.tag"),
        // The newer version Homelab found, when there is one.
        initialValue: service.version?.update_available
          ? service.version.latest_tag
          : undefined,
      })
    )?.trim();
    if (!tag) return null;
    let request: OwnApplicationOperationRequest = {
      operation: "update_review",
      image_tag: tag,
    };
    let review = await run(service, request);
    const code = review.result?.reason_code;
    if (
      review.result?.outcome === "refused" &&
      (code === "current_version_unknown" || code === "major_change")
    ) {
      const allow = await confirmInApp({
        title: tr("ui.ownApp.update.title", { name }),
        message: tr("ui.ownApp.update.allowMajor", { name, tag }),
        confirmText: tr("ui.ownApp.update.allowMajorApprove"),
        tone: "warning",
      });
      if (!allow) return null;
      request = { ...request, allow_major: true };
      review = await run(service, request);
    }
    const answer = review.result;
    if (answer?.outcome !== "reviewed" || !answer.review_digest) {
      return ownApplicationReason(answer?.reason_code);
    }
    const lines = [
      tr("ui.ownApp.update.confirm", {
        name,
        from: answer.prior?.version || answer.prior?.image || image || "?",
        to: answer.target?.version || tag,
      }),
    ];
    if (answer.replaces_checkpoint) {
      lines.push(
        tr("ui.ownApp.update.replaces", {
          size: byteSize(answer.replaces_checkpoint.retained_bytes),
        }),
      );
    }
    const approved = await confirmInApp({
      title: tr("ui.ownApp.update.title", { name }),
      message: lines.join("\n"),
      confirmText: tr("ui.ownApp.update.approve"),
      tone: "warning",
    });
    if (!approved) return null;
    const done = await execute(service, review, "update");
    const outcome = ownApplicationOutcome(service, done, "update");
    await noticeInApp({ title: name, message: outcome.message });
    return outcome.ok ? null : outcome.message;
  } catch (error) {
    return requestError(error);
  }
}

/** Restore or discard the data checkpoint of the latest tag update. */
export async function runOwnApplicationCheckpoint(
  service: CanonicalService,
  mode: "rollback" | "discard",
): Promise<string | null> {
  const checkpoint = service.own_application?.status?.checkpoint;
  if (!checkpoint) return null;
  const name = appName(service);
  const size = byteSize(checkpoint.retained_bytes);
  try {
    return await reviewAndApprove(
      service,
      {
        operation:
          mode === "discard"
            ? "checkpoint_discard_review"
            : "checkpoint_rollback_review",
        checkpoint: checkpoint.operation_id,
      },
      () =>
        confirmInApp({
          title:
            mode === "discard"
              ? tr("ui.ownApp.discard.title")
              : tr("ui.ownApp.restore.title"),
          message:
            mode === "discard"
              ? tr("ui.ownApp.discard.confirm", { name, size })
              : tr("ui.ownApp.restore.confirm", { name, size }),
          confirmText:
            mode === "discard"
              ? tr("ui.ownApp.discard")
              : tr("ui.ownApp.restoreData"),
          tone: mode === "discard" ? "danger" : "warning",
        }),
      mode === "discard" ? "checkpoint-discard" : "checkpoint-rollback",
    );
  } catch (error) {
    return requestError(error);
  }
}

/** Back up the node now (every own application volume) after approval. */
export async function runOwnApplicationBackup(
  service: CanonicalService,
): Promise<string | null> {
  try {
    const approved = await confirmInApp({
      title: tr("ui.ownApp.backup.title"),
      message: tr("ui.ownApp.backup.confirm"),
      confirmText: tr("ui.ownApp.backup"),
    });
    if (!approved) return null;
    const done = await run(service, {
      operation: "backup",
      owner_approved: true,
    });
    const outcome = ownApplicationOutcome(service, done, "backup");
    await noticeInApp({ title: appName(service), message: outcome.message });
    return outcome.ok ? null : outcome.message;
  } catch (error) {
    return requestError(error);
  }
}

/** Read the signed status (projected onto the row for the cards). */
export async function refreshOwnApplicationStatus(
  service: CanonicalService,
): Promise<string | null> {
  try {
    const done = await run(service, { operation: "status" });
    const outcome = ownApplicationOutcome(service, done, "status");
    return outcome.ok || done.result?.outcome === "observation_unavailable"
      ? null
      : outcome.message;
  } catch (error) {
    return requestError(error);
  }
}

/** The redacted log tail of every container of the app. */
export async function readOwnApplicationLogs(
  service: CanonicalService,
): Promise<{ text: string } | { error: string }> {
  try {
    const done = await run(service, { operation: "logs" });
    if (done.result?.outcome !== "observed") {
      return { error: ownApplicationReason(done.result?.reason_code) };
    }
    return { text: done.result.logs ?? "" };
  } catch (error) {
    return { error: requestError(error) };
  }
}

/**
 * Stores what the app is called and shown as; nothing changes on the server.
 * `field` names the part of the profile that was not admitted.
 */
export async function saveOwnApplicationProfile(
  service: CanonicalService,
  profile: OwnApplicationProfile,
): Promise<{ field?: string; message: string } | null> {
  try {
    await setOwnApplicationProfile(service.id, profile);
    return null;
  } catch (error) {
    const details =
      error instanceof ApiRequestError
        ? (error.details as
            | { reason_code?: unknown; field?: unknown }
            | undefined)
        : undefined;
    if (details?.reason_code !== "own_application_profile_invalid") {
      return { message: requestError(error) };
    }
    const field =
      typeof details.field === "string"
        ? details.field.replace(/^profile\./, "")
        : "";
    const link = /^links\[(\d+)\]/.exec(field);
    if (link) {
      return {
        field,
        message: tr("ui.ownApp.profile.linkInvalid", {
          number: Number(link[1]) + 1,
        }),
      };
    }
    return {
      field,
      message: tr(
        field === "icon"
          ? "ui.ownApp.profile.iconUnknown"
          : "ui.ownApp.profile.invalid",
      ),
    };
  }
}

/** The health of the app from its last status observation. */
export function ownApplicationHealth(
  service: Pick<CanonicalService, "own_application">,
): string {
  const status = service.own_application?.status;
  if (!status?.observed || !status.containers?.length) return "unknown";
  if (status.containers.some((c) => c.health === "unhealthy"))
    return "unhealthy";
  if (status.containers.some((c) => c.state !== "running")) return "stopped";
  if (status.containers.some((c) => c.health === "starting")) return "starting";
  if (status.containers.every((c) => c.health === "healthy")) return "healthy";
  return "running";
}
