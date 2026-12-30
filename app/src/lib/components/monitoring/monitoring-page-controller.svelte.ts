import { onDestroy, onMount } from "svelte";
import { parseApiError } from "#lib/api/errors.js";
import {
  getActiveAlerts,
  getAvailabilityReport,
  type AlertState,
  type AvailabilityReport,
  type AvailabilityWindow,
} from "#lib/api/monitoring.js";
import {
  detachSelfOwnedServer,
  listCanonicalServers,
  type CanonicalServer,
} from "#lib/api/registry.js";
import {
  listCanonicalServices,
  type CanonicalService,
} from "#lib/api/services.js";
import { tr } from "#lib/i18n.svelte.js";
import { toast } from "#lib/stores/toast.js";
import {
  buildInventoryById,
  buildServiceCountByServer,
  countOfflineServers,
  MONITORING_HASH_SECTIONS,
  REFRESH_INTERVAL_MS,
  sortAvailabilityEpisodes,
} from "./monitoring-helpers.js";

export function createMonitoringPageController() {
  let inventoryServers = $state<CanonicalServer[]>([]);
  let canonicalServices = $state<CanonicalService[]>([]);
  let servicesUnavailable = $state(false);
  let storageRefreshKey = $state(0);
  let refreshInFlight = false;
  let inventoryUnavailable = $state(false);
  let inventoryStale = $state(false);
  let availability = $state<AvailabilityReport | null>(null);
  let availabilityUnavailable = $state(false);
  let availabilityWindow = $state<AvailabilityWindow>("30d");
  let alerts = $state<AlertState[]>([]);
  let alertsUnavailable = $state(false);
  let loading = $state(true);
  let error = $state<string | null>(null);
  let pendingDetach = $state<CanonicalServer | null>(null);
  let detachError = $state<string | null>(null);
  let detaching = $state(false);

  let pageActive = true;
  let refreshInterval: ReturnType<typeof setInterval> | null = null;

  const inventoryById = $derived(buildInventoryById(inventoryServers));
  const serviceCountByServer = $derived(
    buildServiceCountByServer(canonicalServices),
  );
  const offlineCount = $derived(countOfflineServers(inventoryServers));
  const availabilityEpisodes = $derived(sortAvailabilityEpisodes(availability));

  async function refreshInventory() {
    const [serverResult, serviceResult] = await Promise.allSettled([
      listCanonicalServers(),
      listCanonicalServices(),
    ]);
    if (!pageActive) return;
    if (serverResult.status === "fulfilled") {
      inventoryServers = serverResult.value;
      inventoryUnavailable = false;
      inventoryStale = false;
    } else {
      // Keep the last verified fleet visible and say it is stale. Replacing it
      // with an error hides state we still know and makes a reachable node
      // look like a missing one.
      inventoryUnavailable = inventoryServers.length === 0;
      inventoryStale = inventoryServers.length > 0;
    }
    servicesUnavailable = serviceResult.status !== "fulfilled";
    if (serviceResult.status === "fulfilled")
      canonicalServices = serviceResult.value;
  }

  async function refreshAvailability() {
    try {
      const report = await getAvailabilityReport(availabilityWindow);
      if (!pageActive) return;
      availability = report;
      availabilityUnavailable = false;
    } catch {
      // A deployment whose backend predates the projection loses the section
      // rather than showing an invented zero.
      if (pageActive) availabilityUnavailable = true;
    }
  }

  async function refreshAlerts() {
    try {
      const firing = await getActiveAlerts();
      if (!pageActive) return;
      alerts = firing.filter((alert) => alert.active);
      alertsUnavailable = false;
    } catch {
      // Keep the last list on screen and say it could not be refreshed.
      if (pageActive) alertsUnavailable = true;
    }
  }

  async function refresh() {
    if (refreshInFlight) return;
    refreshInFlight = true;
    loading = true;
    error = null;
    await refreshInventory();
    await refreshAvailability();
    await refreshAlerts();
    refreshInFlight = false;
    if (!pageActive) return;
    storageRefreshKey++;
    if (inventoryUnavailable && availabilityUnavailable) {
      error = tr("ui.monitoring.monitoringDataCouldNotBe");
    }
    loading = false;
  }

  function selectAvailabilityWindow(next: AvailabilityWindow) {
    if (next === availabilityWindow) return;
    availabilityWindow = next;
    void refreshAvailability();
  }

  function requestDetach(server: CanonicalServer) {
    pendingDetach = server;
    detachError = null;
  }

  function closeDetach() {
    pendingDetach = null;
    detachError = null;
  }

  async function confirmDetach() {
    const server = pendingDetach;
    if (!server || detaching) return;
    detaching = true;
    detachError = null;
    try {
      await detachSelfOwnedServer(server.id);
      pendingDetach = null;
      toast.success(tr("monitoring.serverRemoved", { name: server.name }));
      await refresh();
    } catch (err) {
      const message =
        parseApiError(err).message ||
        tr("ui.monitoring.serverCouldNotBeRemoved");
      if (pendingDetach) detachError = message;
      else toast.error(message);
    } finally {
      detaching = false;
    }
  }

  /**
   * The history section only exists once the availability read resolves, so a
   * `#history` arrival is past the browser's own scroll attempt by the time
   * there is anything to scroll to. Honour the hash when the section appears,
   * once, and never fight a scroll the reader started themselves.
   */
  let hashHandled = false;
  $effect(() => {
    // `availability` gates the history section; the others are on the page
    // from the first render, so this only has to wait for that one.
    void availability;
    void availabilityUnavailable;
    if (hashHandled) return;
    if (typeof window === "undefined") return;
    const id = window.location.hash.slice(1);
    if (
      !MONITORING_HASH_SECTIONS.includes(
        id as (typeof MONITORING_HASH_SECTIONS)[number],
      )
    )
      return;
    const target = document.getElementById(id);
    if (!target) return;
    hashHandled = true;
    target.scrollIntoView({ behavior: "smooth", block: "start" });
  });

  onMount(() => {
    pageActive = true;
    void refresh();
    refreshInterval = setInterval(() => void refresh(), REFRESH_INTERVAL_MS);
  });

  onDestroy(() => {
    pageActive = false;
    if (refreshInterval) clearInterval(refreshInterval);
  });

  return {
    get inventoryServers() {
      return inventoryServers;
    },
    get canonicalServices() {
      return canonicalServices;
    },
    get servicesUnavailable() {
      return servicesUnavailable;
    },
    get storageRefreshKey() {
      return storageRefreshKey;
    },
    get inventoryUnavailable() {
      return inventoryUnavailable;
    },
    get inventoryStale() {
      return inventoryStale;
    },
    get availability() {
      return availability;
    },
    get availabilityUnavailable() {
      return availabilityUnavailable;
    },
    get availabilityWindow() {
      return availabilityWindow;
    },
    get alerts() {
      return alerts;
    },
    get alertsUnavailable() {
      return alertsUnavailable;
    },
    get loading() {
      return loading;
    },
    get error() {
      return error;
    },
    get pendingDetach() {
      return pendingDetach;
    },
    get detachError() {
      return detachError;
    },
    get detaching() {
      return detaching;
    },
    get inventoryById() {
      return inventoryById;
    },
    get serviceCountByServer() {
      return serviceCountByServer;
    },
    get offlineCount() {
      return offlineCount;
    },
    get availabilityEpisodes() {
      return availabilityEpisodes;
    },
    refresh,
    refreshAlerts,
    selectAvailabilityWindow,
    requestDetach,
    closeDetach,
    confirmDetach,
  };
}
