import * as Sentry from "@sentry/sveltekit";
import { errorBudget } from "@kombiverselabs/observability/error-budget";
import { loadClientBootstrap } from "#lib/client/bootstrap.js";
import { preloadActiveLocale } from "#lib/i18n.svelte.js";
import { installLegacyBrowserSupport } from "#lib/client/legacy-browser.js";
import { installStaleBuildReload, isReloadingForNewBuild } from "#lib/client/stale-build.js";
import { scrubSentryEvent } from "#lib/observability/sentry-scrub.js";

declare const __SENTRY_RELEASE__: string | undefined;

// Module-level on purpose: the router imports a route node only after this
// module has evaluated, so a pre-ES2022 engine gets its missing `.at` and a
// failed chunk preload reloads the current build before the route reports it.
installLegacyBrowserSupport();
installStaleBuildReload();

// Sentry is initialized from the runtime boot config (ADR-033 OQ2): the static
// bundle carries no baked-in DSN, and selfhost-oss/local deployments stay
// telemetry-free unless the backend explicitly provides one.
export const init = async () => {
  // The router waits for init, so the first page already renders in the
  // person's language; the catalog loads while the boot config is read.
  const [bootstrap] = await Promise.all([
    loadClientBootstrap(),
    preloadActiveLocale(),
  ]);
  const dsn = bootstrap.telemetry.sentry.dsn;
  if (!dsn) {
    return;
  }

  const environment = bootstrap.telemetry.sentry.environment || "prod";
  const release =
    bootstrap.telemetry.sentry.release || __SENTRY_RELEASE__ || undefined;

  Sentry.init({
    dsn,
    environment,
    release,
    sendDefaultPii: false,
    tracesSampleRate:
      environment === "prod" || environment === "production" ? 0.1 : 1.0,
    replaysSessionSampleRate: 0,
    replaysOnErrorSampleRate: 0,
    // OBSERVABILITY-STANDARD §4.1: one event per subject and failure per hour;
    // repeats are counted on the next allowed event. The scrubber runs first.
    // A page being replaced by the new build reports nothing (stale-build.ts).
    beforeSend: errorBudget({}, (event: any) =>
      isReloadingForNewBuild() ? null : scrubSentryEvent(event),
    ),
  });

  Sentry.setTag("service", "kombify-homelab-frontend");
};

const reportError = Sentry.handleErrorWithSentry();

export const handleError: typeof reportError = (input) =>
  isReloadingForNewBuild() ? { message: "Loading the new version" } : reportError(input);
