/**
 * A deploy replaces the hashed route chunks and their CSS. A tab opened before
 * the deploy still asks for the old file names, so a lazy route fails with
 * "Unable to preload CSS for <url>" (KOMBIFY-HOMELAB-2J) or a module fetch
 * error. Vite announces that failure as `vite:preloadError` before the route
 * throws. The cure is loading the new build, so the app reloads once instead of
 * surfacing the failure; a failure on the next page load within a minute is a
 * real outage and stays visible.
 *
 * One stale route fires several events in the same page: one per missing CSS
 * file, then one for the JS import itself. Once this page has scheduled the
 * reload, every further event is part of the same stale build and is
 * cancelled too. A cancelled preload resolves the route import to `undefined`,
 * so the router then fails reading the module; that error and anything else
 * the page reports while it is being replaced is dropped (`isReloadingForNewBuild`).
 */
const RELOAD_KEY = "homelab.staleBuildReloadAt";
const RELOAD_WINDOW_MS = 60_000;

let reloadScheduled = false;
let suppressedPreloadCount = 0;

/** Whether this page is being replaced by the new build. */
export function isReloadingForNewBuild(): boolean {
  return reloadScheduled;
}

/**
 * Runs an optional dynamic import (such as lazy telemetry) without letting a
 * failed chunk preload trigger a full-page stale-build reload.
 */
export async function withoutStaleBuildReload<T>(
  fn: () => Promise<T>,
): Promise<T> {
  suppressedPreloadCount += 1;
  try {
    return await fn();
  } finally {
    suppressedPreloadCount -= 1;
  }
}

/** Reloads the page once per minute; returns whether it did. */
export function reloadForNewBuild(
  storage:
    | Pick<Storage, "getItem" | "setItem">
    | undefined = globalThis.sessionStorage,
  reload: () => void = () => globalThis.location.reload(),
  now = Date.now(),
): boolean {
  if (reloadScheduled) return true;
  try {
    const last = Number(storage?.getItem(RELOAD_KEY) ?? 0);
    if (Number.isFinite(last) && now - last < RELOAD_WINDOW_MS) return false;
    storage?.setItem(RELOAD_KEY, String(now));
  } catch {
    // Storage can be unavailable (private mode); reload once regardless.
  }
  reloadScheduled = true;
  reload();
  return true;
}

/** Installed before the router loads a route, so the stale preload is caught. */
export function installStaleBuildReload(
  target: Pick<Window, "addEventListener"> = window,
): void {
  target.addEventListener("vite:preloadError", (event) => {
    if (suppressedPreloadCount > 0 || globalThis.navigator?.onLine === false) {
      return;
    }
    if (reloadForNewBuild()) event.preventDefault();
  });
}
