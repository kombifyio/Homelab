import { onHostRefresh } from "#lib/stores/postMessageBridge.js";
import { onMount } from "svelte";
import type { ControllerBookkeeping, DashboardLoaderHost } from "./host.js";
import {
  clearLoadRetryTimer,
  refreshHomelabDeployments,
  seedDashboardFromCache,
} from "./loaders.js";

export function registerDashboardEffects(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
): void {
  $effect(() => {
    const at = host.loadRetryAt;
    if (at === null) {
      host.loadRetrySeconds = null;
      return;
    }
    const tick = () => {
      host.loadRetrySeconds = Math.max(0, Math.ceil((at - Date.now()) / 1000));
    };
    tick();
    const interval = setInterval(tick, 1000);
    return () => clearInterval(interval);
  });

  $effect(() => {
    // Keep operations fresh for every deployment. An active wizard run keeps
    // the timer alive too: the banner must update while the first deployment
    // has no stack row yet.
    if (host.deployments.length > 0 || host.activeWizardRun) {
      // A rollout started elsewhere (API, Companion agent) is queued or
      // running: follow it closely, one overlap-guarded refresh at a time.
      // Otherwise the slow cadence applies. A hidden tab never polls; it
      // re-reads once when it becomes visible again (below).
      const period = host.showRuntimeProgress ? 5_000 : 15_000;
      bookkeeping.refreshInterval = setInterval(() => {
        if (document.visibilityState === "hidden") return;
        void host.refreshDashboardContext();
      }, period);
    }

    return () => {
      if (bookkeeping.refreshInterval) {
        clearInterval(bookkeeping.refreshInterval);
        bookkeeping.refreshInterval = null;
      }
    };
  });

  // Something outside this page can start or change a rollout (the embedding
  // portal, another tab). Re-read at once instead of waiting for the next poll:
  // when the host asks, and when this tab becomes visible again. The refresh
  // guards itself against overlap.
  $effect(() => {
    const refreshNow = () => {
      if (!host.loading) void host.refreshDashboardContext();
    };
    // The refresh re-reads the deployments this page already knows. A first
    // deployment created outside the page only shows up through the full load.
    const stopHostRefresh = onHostRefresh(() => {
      if (host.loading) return;
      if (host.deployments.length === 0) void host.load();
      else void host.refreshDashboardContext();
    });
    const onVisibility = () => {
      if (document.visibilityState === "visible") refreshNow();
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      stopHostRefresh();
      document.removeEventListener("visibilitychange", onVisibility);
    };
  });

  $effect(() => {
    if (!host.memberConfirmationOpen) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "hidden") return;
      void refreshHomelabDeployments(host);
    }, 5_000);
    return () => clearInterval(timer);
  });
}

export function registerDashboardMount(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
  startQuickActions: () => () => void,
): void {
  onMount(startQuickActions);
  onMount(() => {
    seedDashboardFromCache(host, bookkeeping);
    void host.load();

    return () => {
      clearLoadRetryTimer(host, bookkeeping);
    };
  });
}
