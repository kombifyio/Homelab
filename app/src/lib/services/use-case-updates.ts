/**
 * The update hint of an installed use case: what the apps behind it say about
 * their newer versions, in one badge and one line that names those apps.
 */
import type {
  ServiceApplication,
  ServiceVersionInfo,
} from "#lib/api/services.js";
import type { InstalledUseCaseConfiguration } from "#lib/api/useCaseConfiguration.js";
import { updatesItself, updatingTo } from "#lib/service-card-adapter.js";
import { tr } from "#lib/i18n.svelte.js";
import { applicationVersion } from "./application-card.js";
import { applicationIdentities, owningUseCase } from "./use-case-owner.js";

export interface UseCaseUpdate {
  label: string;
  /** The apps concerned with their new versions, e.g. "Immich 1.132.0". */
  apps: string;
  security: boolean;
  /** Where the person starts it; absent while nobody has to. */
  href?: string;
}

/**
 * The app's own newer version. A pending StackKits release names its own
 * version, so it counts only when the app itself has a newer one.
 */
function newerVersion(version: ServiceVersionInfo): string | undefined {
  if (!version.update_available) return undefined;
  return version.update_mode === "stackkit_upgrade"
    ? (version.security_fix?.version ?? version.newer_versions?.[0]?.version)
    : version.latest;
}

export function useCaseUpdate(
  useCase: InstalledUseCaseConfiguration,
  useCases: readonly InstalledUseCaseConfiguration[],
  applications: readonly ServiceApplication[],
): UseCaseUpdate | undefined {
  const waiting = applications.flatMap((application) => {
    const version = applicationVersion(application);
    if (!version) return [];
    const running = updatingTo(version);
    const to = running ?? newerVersion(version);
    if (
      !to ||
      owningUseCase(useCases, applicationIdentities(application)) !== useCase
    )
      return [];
    return [
      {
        application,
        to,
        running: Boolean(running),
        alone: updatesItself(version),
        bundled: version.update_mode === "bundled",
        security: !running && Boolean(version.security_fix),
      },
    ];
  });
  if (waiting.length === 0) return undefined;
  const security = waiting.some((app) => app.security);
  // The first one the person has to start, a security fix before the others.
  const manual = waiting
    .filter((app) => !app.alone && !app.bundled)
    .sort((a, b) => Number(b.security) - Number(a.security))[0];
  return {
    label: security
      ? tr("ui.serviceCards.update.securityFix")
      : waiting.some((app) => app.running)
        ? tr("ui.installedUseCases.update.updating")
        : manual
          ? tr("ui.installedUseCases.update.available")
          : waiting.some((app) => app.alone)
            ? tr("ui.installedUseCases.update.automatic")
            : tr("ui.installedUseCases.update.bundled"),
    apps: waiting
      .map((app) => `${app.application.display_name} ${app.to}`)
      .join(" · "),
    security,
    href: manual
      ? `/services/${encodeURIComponent(manual.application.application_id)}`
      : undefined,
  };
}
