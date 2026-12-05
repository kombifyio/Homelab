import { loadClientBootstrap } from "#lib/client/bootstrap.js";
import { preloadActiveLocale } from "#lib/i18n.svelte.js";
import { installLegacyBrowserSupport } from "#lib/client/legacy-browser.js";
import {
  installStaleBuildReload,
  isReloadingForNewBuild,
  withoutStaleBuildReload,
} from "#lib/client/stale-build.js";
import {
  bufferEarlyErrors,
  disableSentry,
  enableSentry,
  withSentry,
} from "#lib/observability/sentry-lazy.js";
import { shouldCaptureClientError } from "#lib/observability/client-error.js";

declare const __SENTRY_RELEASE__: string | undefined;

let flushPendingSentry: (() => void) | null = null;

// Module-level on purpose: the router imports a route node only after this
// module has evaluated, so a pre-ES2022 engine gets its missing `.at` and a
// failed chunk preload reloads the current build before the route reports it.
installLegacyBrowserSupport();
installStaleBuildReload();
// The Sentry SDK loads after the first page (see sentry-lazy.ts); page errors
// raised before it is there are kept and reported once it is.
bufferEarlyErrors();

// Sentry is initialized from the runtime boot config (ADR-033 OQ2): the static
// bundle carries no baked-in DSN, and selfhost-oss/local deployments stay
// telemetry-free unless the backend explicitly provides one. The SDK is its own
// chunk, fetched when the browser is idle, and never fetched without a DSN.
export const init = async () => {
  // The router waits for init, so the first page already renders in the
  // person's language; the catalog loads while the boot config is read.
  const [bootstrap] = await Promise.all([
    loadClientBootstrap(),
    preloadActiveLocale(),
  ]);
  const dsn = bootstrap.telemetry.sentry.dsn;
  if (!dsn) {
    disableSentry();
    return;
  }

  const environment = bootstrap.telemetry.sentry.environment || "prod";
  const release =
    bootstrap.telemetry.sentry.release || __SENTRY_RELEASE__ || undefined;

  let started = false;
  let cancelIdle: (() => void) | null = null;
  const start = () => {
    if (started) return;
    started = true;
    flushPendingSentry = null;
    cancelIdle?.();
    cancelIdle = null;
    void enableSentry(async () => {
      const { loadSentryClient } = await withoutStaleBuildReload(
        () => import("#lib/observability/sentry-client.js"),
      );
      return loadSentryClient({ dsn, environment, release });
    });
  };
  flushPendingSentry = start;
  if (typeof requestIdleCallback === "function") {
    const id = requestIdleCallback(start, { timeout: 4000 });
    cancelIdle = () => {
      if (typeof cancelIdleCallback === "function") cancelIdleCallback(id);
    };
  } else {
    const id = setTimeout(start, 1000);
    cancelIdle = () => clearTimeout(id);
  }
};

export const handleError = (input: {
  error: unknown;
  status?: number;
  kind?: string;
}) => {
  if (isReloadingForNewBuild()) return { message: "Loading the new version" };
  if (shouldCaptureClientError(input)) {
    withSentry((Sentry) =>
      Sentry.captureException(input.error, {
        mechanism: {
          type: "auto.function.sveltekit.handle_error",
          handled: false,
        },
      }),
    );
    flushPendingSentry?.();
  }
  // SvelteKit's own default for an error nobody caught: log it after capture
  // so Sentry's console instrumentation does not add a redundant self-breadcrumb.
  if (!input.kind || input.kind === "unknown") console.error(input.error);
};
