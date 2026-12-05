/**
 * Sentry without the SDK on the hydration path.
 *
 * The Sentry client SDK is ~140 kB of JavaScript that nothing needs before the
 * first page renders, and a deployment without a telemetry DSN never needs it
 * at all. Callers therefore reach the SDK through `withSentry`, which runs the
 * call at once when the SDK is loaded and otherwise keeps it (bounded) until
 * `enableSentry` has loaded and initialised it. `disableSentry` (no DSN, or
 * the SDK could not be fetched) drops what was kept and makes later calls
 * no-ops, exactly what an uninitialised SDK did before.
 *
 * Errors the page raises before the SDK is there are kept too (a few of them)
 * and reported once it is, so the load window does not hide a boot failure.
 */
import type * as SentrySdk from "@sentry/sveltekit";

/**
 * The part of the SDK the app uses. A named list on purpose: handing out the
 * whole module namespace would keep every SDK export in the lazy chunk.
 */
export type Sentry = Pick<
  typeof SentrySdk,
  | "captureException"
  | "captureMessage"
  | "setContext"
  | "setTag"
  | "setTags"
  | "setUser"
  | "withScope"
>;
type Call = (sentry: Sentry) => void;

/** Calls (tags, user, captures) kept while the SDK is not loaded yet. */
export const MAX_BUFFERED_CALLS = 100;
/** Page errors kept while the SDK is not loaded yet. */
export const MAX_BUFFERED_ERRORS = 10;
const MAX_LOAD_ATTEMPTS = 3;

type State = "pending" | "loading" | "ready" | "disabled";
type EventTargetLike = Pick<Window, "addEventListener" | "removeEventListener">;

let state: State = "pending";
let sdk: Sentry | null = null;
let nextSeq = 0;
let calls: { seq: number; call: Call }[] = [];
let earlyErrors: { seq: number; error: unknown; mechanism: string }[] = [];
let errorTarget: EventTargetLike | null = null;
let cancelRetryWait: (() => void) | null = null;

function run(call: Call, sentry: Sentry): void {
  try {
    call(sentry);
  } catch {
    // Telemetry never breaks the page that reports.
  }
}

/** Run `call` with the Sentry SDK now, or as soon as it is loaded. */
export function withSentry(call: Call): void {
  if (state === "disabled") return;
  if (sdk) {
    run(call, sdk);
    return;
  }
  if (calls.length >= MAX_BUFFERED_CALLS) calls.shift();
  calls.push({ seq: nextSeq++, call });
}

function onError(event: ErrorEvent): void {
  keepEarlyError(
    event.error ?? event.message,
    "auto.browser.global_handlers.onerror",
  );
}

function onRejection(event: PromiseRejectionEvent): void {
  keepEarlyError(
    event.reason,
    "auto.browser.global_handlers.onunhandledrejection",
  );
}

function keepEarlyError(error: unknown, mechanism: string): void {
  if (state === "ready" || state === "disabled") return;
  if (earlyErrors.length >= MAX_BUFFERED_ERRORS) earlyErrors.shift();
  earlyErrors.push({ seq: nextSeq++, error, mechanism });
}

/** Start keeping page errors until the SDK takes over (module load of the client hook). */
export function bufferEarlyErrors(
  target: EventTargetLike | undefined = globalThis.window,
): void {
  if (!target || errorTarget || state === "ready" || state === "disabled")
    return;
  errorTarget = target;
  target.addEventListener("error", onError);
  target.addEventListener("unhandledrejection", onRejection);
}

function stopBufferingErrors(): void {
  const target = errorTarget;
  if (!target) return;
  errorTarget = null;
  target.removeEventListener("error", onError);
  target.removeEventListener("unhandledrejection", onRejection);
}

/** No telemetry here (or the SDK is unreachable): forget what was kept, ignore the rest. */
export function disableSentry(): void {
  state = "disabled";
  sdk = null;
  calls = [];
  earlyErrors = [];
  stopBufferingErrors();
  cancelRetryWait?.();
  cancelRetryWait = null;
}

function whenOnline(): Promise<void> {
  return new Promise((resolve) => {
    const finish = () => {
      cancelRetryWait = null;
      resolve();
    };
    const target = globalThis.window;
    if (!target || globalThis.navigator?.onLine !== false) {
      const id = setTimeout(finish, 2000);
      cancelRetryWait = () => {
        clearTimeout(id);
        finish();
      };
      return;
    }
    const onOnline = () => {
      target.removeEventListener("online", onOnline);
      finish();
    };
    cancelRetryWait = () => {
      target.removeEventListener("online", onOnline);
      finish();
    };
    target.addEventListener("online", onOnline, { once: true });
  });
}

function replayInOrder(
  bufferedCalls: { seq: number; call: Call }[],
  bufferedErrors: { seq: number; error: unknown; mechanism: string }[],
  sentry: Sentry,
): void {
  let c = 0;
  let e = 0;
  while (c < bufferedCalls.length || e < bufferedErrors.length) {
    const nextCall = bufferedCalls[c];
    const nextError = bufferedErrors[e];
    if (nextCall && (!nextError || nextCall.seq <= nextError.seq)) {
      run(nextCall.call, sentry);
      c += 1;
    } else if (nextError) {
      run(
        (client) =>
          client.captureException(nextError.error, {
            mechanism: { type: nextError.mechanism, handled: false },
          }),
        sentry,
      );
      e += 1;
    }
  }
}

/**
 * Load the SDK through `load`, run `configure` (init, global tags) once and
 * replay what was kept in chronological order. A failed fetch is tried again
 * (a stale or offline network is no reason to lose telemetry for the whole
 * session); after the last attempt or a configuration error telemetry is
 * switched off for this page. Never rejects.
 */
export async function enableSentry(
  load: () => Promise<{ sentry: Sentry; configure: () => void }>,
): Promise<void> {
  if (state !== "pending") return;
  state = "loading";
  if (globalThis.navigator?.onLine === false) {
    await whenOnline();
    if (state !== "loading") return;
  }
  let loaded: { sentry: Sentry; configure: () => void } | null = null;
  for (let attempt = 1; attempt <= MAX_LOAD_ATTEMPTS; attempt++) {
    try {
      loaded = await load();
      break;
    } catch {
      if (state !== "loading") return;
      if (attempt < MAX_LOAD_ATTEMPTS) {
        await whenOnline();
        if (state !== "loading") return;
      }
    }
  }
  if (state !== "loading" || !loaded) {
    if (state === "loading") disableSentry();
    return;
  }
  try {
    loaded.configure();
  } catch {
    disableSentry();
    return;
  }
  if (state !== "loading") return;
  sdk = loaded.sentry;
  state = "ready";
  stopBufferingErrors();
  const replay = calls;
  const errors = earlyErrors;
  calls = [];
  earlyErrors = [];
  replayInOrder(replay, errors, loaded.sentry);
}
