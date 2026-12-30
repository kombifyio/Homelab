import { homeChangeRefusalText } from "#lib/api/errors.js";
import {
  readApplicationSetup,
  startApplicationSetup,
  type ApplicationSetup,
  type ApplicationSetupJob,
  type ServiceApplication,
} from "#lib/api/services/applications.js";
import type { CanonicalService } from "#lib/api/services/canonical.js";
import { confirmInApp, noticeInApp } from "#lib/dialogs/in-app-dialog.js";
import { getLocale, tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  serviceActionFailureKind,
  serviceActionFailureText,
} from "#lib/services/service-action-failure.js";
import { homeChangeStopped } from "#lib/support/plan.js";

const SETTING_LABELS: Partial<Record<string, MessageKey>> = {
  "server-name": "ui.serviceDetail.setup.setting.serverName",
  "interface-language": "ui.serviceDetail.setup.setting.interfaceLanguage",
  "metadata-language": "ui.serviceDetail.setup.setting.metadataLanguage",
  "metadata-country": "ui.serviceDetail.setup.setting.metadataCountry",
  libraries: "ui.serviceDetail.setup.setting.libraries",
  "libraries/movies": "ui.serviceDetail.setup.setting.libraryMovies",
  "libraries/shows": "ui.serviceDetail.setup.setting.libraryShows",
  "libraries/music": "ui.serviceDetail.setup.setting.libraryMusic",
};

/**
 * The settings of a receipt in the given states, by name. A setting this
 * version has no name for counts once, as "other settings".
 */
export function setupSettingNames(
  setup: ApplicationSetup,
  states: readonly string[],
): string {
  const names = new Set<string>();
  let other = false;
  for (const { id, state } of setup.settings) {
    if (!states.includes(state)) continue;
    const label = Object.hasOwn(SETTING_LABELS, id)
      ? SETTING_LABELS[id]
      : undefined;
    if (label) names.add(tr(label));
    else other = true;
  }
  if (other) names.add(tr("ui.serviceDetail.setup.setting.other"));
  return new Intl.ListFormat(getLocale()).format(names);
}

/** The component whose setup can run on request, if this home can do it. */
export function setupComponent(
  application: ServiceApplication,
): CanonicalService | undefined {
  const id = application.setup?.service_id;
  return id
    ? application.components.find((component) => component.id === id)
    : undefined;
}

export type SetupStep = "checking" | "running" | null;

/**
 * Preview, one approval of what the preview would change, then the setup.
 * Answers why it did not work, or null.
 */
export async function checkApplicationSetup(
  application: ServiceApplication,
  onStep: (step: SetupStep) => void,
): Promise<string | null> {
  const component = setupComponent(application);
  if (!component) return null;
  const app = application.display_name;
  try {
    onStep("checking");
    const preview = await settle(component, false);
    onStep(null);
    if (!preview.result) return failureText(app, preview.error);
    const settings = setupSettingNames(preview.result, ["planned"]);
    if (!settings) {
      await noticeInApp({
        title: app,
        message: tr("ui.serviceDetail.setup.nothingToDo", { app }),
      });
      return null;
    }
    // The preview needs no plan; said before the approval, not after it.
    if (await homeChangeStopped(app)) return null;
    const approved = await confirmInApp({
      title: tr("ui.serviceDetail.setup.confirmTitle", { app }),
      message: tr("ui.serviceDetail.setup.confirmMessage", { app, settings }),
      confirmText: tr("ui.serviceDetail.setup.confirmAction"),
    });
    if (!approved) return null;
    onStep("running");
    const done = await settle(component, true);
    onStep(null);
    if (!done.result) return failureText(app, done.error);
    if (!done.result.complete) return failureText(app, "tailoring_incomplete");
    await noticeInApp({
      title: app,
      message: tr("ui.serviceDetail.setup.finished", { app }),
    });
    return null;
  } catch (error) {
    return (
      homeChangeRefusalText(error) ??
      serviceActionFailureText(serviceActionFailureKind(error))
    );
  } finally {
    onStep(null);
  }
}

async function settle(
  component: CanonicalService,
  ownerApproved: boolean,
): Promise<ApplicationSetupJob> {
  const started = await startApplicationSetup(
    component,
    ownerApproved,
    crypto.randomUUID(),
  );
  for (;;) {
    const job = await readApplicationSetup(component.id, started.job_id ?? "");
    if (!["queued", "running"].includes(job.status)) return job;
    await new Promise((resolve) => setTimeout(resolve, 1500));
  }
}

/** One sentence for a job that failed, by its reason code. */
function failureText(app: string, reason?: string): string {
  switch (reason) {
    case "tailoring_incomplete":
      return tr("ui.serviceDetail.setup.incomplete", { app });
    case "guard_update_required":
      return tr("ui.serviceDetail.database.reasonGuard");
    case "tailoring_busy":
      return serviceActionFailureText("running");
    case "service_locked":
      return serviceActionFailureText("locked");
    case "application_operate_denied":
      return serviceActionFailureText("denied");
    case "application_setup_no_answer":
      return serviceActionFailureText("offline");
    case "application_setup_release_unavailable":
    case "tailoring_level_required":
    case "tailoring_unavailable":
      return serviceActionFailureText("unavailable");
    default:
      return serviceActionFailureText("failed");
  }
}
