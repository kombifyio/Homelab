/**
 * The Sentry SDK and its initialisation: the one module that imports
 * `@sentry/sveltekit` at run time, loaded on demand by `hooks.client.ts`
 * through `sentry-lazy.ts` so the SDK stays out of the entry bundle.
 */
import * as Sentry from "@sentry/sveltekit";
import { errorBudget } from "@kombiverselabs/observability/error-budget";
import { isReloadingForNewBuild } from "#lib/client/stale-build.js";
import { scrubSentryEvent } from "./sentry-scrub.js";
import type { Sentry as SentryApi } from "./sentry-lazy.js";

export interface SentryClientConfig {
  dsn: string;
  environment: string;
  release: string | undefined;
}

export function loadSentryClient(config: SentryClientConfig): {
  sentry: SentryApi;
  configure: () => void;
} {
  return {
    sentry: {
      captureException: Sentry.captureException,
      captureMessage: Sentry.captureMessage,
      setContext: Sentry.setContext,
      setTag: Sentry.setTag,
      setTags: Sentry.setTags,
      setUser: Sentry.setUser,
      withScope: Sentry.withScope,
    },
    configure: () => {
      Sentry.init({
        dsn: config.dsn,
        environment: config.environment,
        release: config.release,
        sendDefaultPii: false,
        tracesSampleRate:
          config.environment === "prod" || config.environment === "production"
            ? 0.1
            : 1.0,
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
    },
  };
}
