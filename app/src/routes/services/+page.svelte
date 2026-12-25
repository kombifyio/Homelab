<script lang="ts">
  import { offeringPlacement, serverRoleName } from "#lib/dashboard/homelab-model.js";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import {
    tr,
    trn,
    stateLabel,
    formatDate,
    type MessageKey,
  } from "#lib/i18n.svelte.js";
  import { onMount } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import { goto, pushState, replaceState } from "$app/navigation";
  import { page } from "$app/state";
  import {
    listCanonicalServers,
    listServiceRegistry,
    deleteRegistryService,
    type CanonicalServer,
    type RegistryServer,
    type RegistryService,
    type ServiceRegistryPayload,
  } from "#lib/api/registry.js";
  import { getMonitoringCockpit } from "#lib/api/monitoring.js";
  import { canonicalServerAxes } from "#lib/server-card-adapter.js";
  import {
    addServerHref,
    placeUseCasesHref,
    serverDetailHref,
  } from "#lib/server-links.js";
  import {
    applyCockpitRefreshError,
    applyCockpitRefreshSuccess,
    beginCockpitRefresh,
    type CockpitRefreshState,
  } from "#lib/monitoring/cockpit-snapshot.js";
  import { getJob, type JobDetail } from "#lib/api/jobs.js";
  import { getServerAccess, type ServerAccess } from "#lib/api/server-access.js";
  import { containerTerminalTarget } from "#lib/services/application-access.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    applicationMoveOutcome,
    applicationUnwindFailureKey,
    moveStatusActive,
    moveStatusDisplay,
    startApplicationMove,
    startApplicationUnwind,
    applicationMoveRefusalKey,
    type ApplicationMoveRequest,
    type MoveStatusDisplay,
  } from "#lib/api/applicationMove.js";
  import {
    clearExtendWizardIdempotencyKey,
    mintExtendWizardIdempotencyKey,
  } from "#lib/wizard/idempotency-keys.js";
  import {
    applicationsOnBoard,
    blockedMoveTargetsFor as blockedMoveTargetsAmong,
    cockpitServerFor,
    ineligibleDestinationsByServer,
    isHostUnit,
    placementServerKey,
    moveTargetsFor as moveTargetsAmong,
    serverCapacity,
    serviceAccessEnabled as serviceAccessEnabledFor,
    serviceMeta,
    unmanagedOn,
    type PlacementCard,
    type PlacementColumn,
    type ServerCapacity,
    type UnmanagedCard,
  } from "#lib/services/placement.js";
  import { moveIneligibleLabel } from "#lib/services/move-copy.js";
  import {
    applicationRemoval,
    loadInstalledUseCases,
    type InstalledUseCasesByStack,
  } from "#lib/services/use-case-owner.js";
  import {
    listCanonicalServicesReport,
    listServiceApplicationsReport,
    type CanonicalService,
    type ServiceApplication,
    type ServiceRowRejection,
  } from "#lib/api/services.js";
  import {
    openServiceUrl,
    serviceCardLogo,
    serviceCardLogoDomain,
    serviceCardLogoSrc,
    serviceCardUpdate,
    serviceCardVersionNotice,
    serviceCardUpdateClass,
    serviceCardVersion,
    serviceIsLocked,
    serviceLockReason,
    serviceOpenUrl,
    serviceCardStatus as resolveServiceCardStatus,
    serviceCardStatusMessage as resolveServiceCardStatusMessage,
    serviceHasActiveMigration,
    type GovernedServiceAction,
  } from "#lib/service-card-adapter.js";
  import { applicationReading } from "#lib/services/application-reading.js";
  import {
    ServiceActionTracker,
    actionFailed,
    actionState,
  } from "#lib/services/service-action-tracker.svelte.js";
  import {
    actionLabel,
    adoptionDeniedReason,
    adoptionUnavailableReason,
    applicationActionLines,
    applicationActions,
    applicationCardActions,
    componentCardActions,
    runApplicationAction,
    runComponentAction,
    type AppAction,
    type ApplicationAction,
  } from "#lib/services/application-actions.js";
  import {
    applicationLocked,
    applicationOwnership,
    applicationPlacement,
    applicationVersion,
    componentState,
    runtimePlacement,
  } from "#lib/services/application-card.js";
  import ServiceList, {
    type ServiceListGroup,
    type ServiceListItem,
  } from "#lib/components/inventory/ServiceList.svelte";
  import ServiceMoveDialog from "#lib/components/inventory/ServiceMoveDialog.svelte";
  import PlacementBoard from "#lib/components/inventory/PlacementBoard.svelte";
  import PlacementClassBoard from "#lib/components/inventory/PlacementClassBoard.svelte";
  import InstalledUseCases from "#lib/components/hub/InstalledUseCases.svelte";
  import {
    columnsWithoutLifted,
    partitionPlacementBoard,
  } from "#lib/services/placement-classes.js";
  import {
    PLACEMENT_BOARD_CLASSES_FLAG,
    features,
    getDefaultEnabled,
  } from "#lib/stores/features.js";
  import {
    terminalFactText,
    terminalFactsShown,
  } from "#lib/components/server-access/terminal-facts.js";
  import ServiceAdoptionDialog from "#lib/components/inventory/ServiceAdoptionDialog.svelte";
  import StackItDialog from "#lib/components/inventory/StackItDialog.svelte";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import ApplicationDetailSheet from "#lib/components/dashboard/ApplicationDetailSheet.svelte";
  import {
    type ServiceCardAction,
    type ServiceDetailTab,
    type ServicePlacement,
    type ServiceStatusKind,
  } from "@kombiverselabs/ui/service";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import type { EntityAction, EntityIcon } from "@kombiverselabs/ui/entity";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import {
    Button as LinkButton,
    SegmentedControl,
  } from "@kombiverselabs/ui/primitives";
  import {
    AlertTriangle,
    ArrowRightLeft,
    ChevronDown,
    Info,
    Layers,
    Plus,
    Trash2,
  } from "@lucide/svelte";

  const emptyRegistry: ServiceRegistryPayload = {
    catalog: [],
    kit_deployments: [],
    servers: [],
    services: [],
  };

  let registry = $state<ServiceRegistryPayload>(emptyRegistry);
  let canonicalServices = $state<CanonicalService[]>([]);
  /** The server registry; only adds status and links to the board's columns. */
  let canonicalServers = $state<CanonicalServer[]>([]);
  let serviceApplications = $state<ServiceApplication[]>([]);
  let loading = $state(true);
  let inventoryLoading = $state(true);
  let saving = $state(false);
  let registryError = $state<string | null>(null);
  let inventoryError = $state<string | null>(null);
  let actionError = $state<string | null>(null);
  /** Rows the client could not read; the rest of the list still renders. */
  let inventoryRejected = $state<ServiceRowRejection[]>([]);
  /** Installed use cases per StackKit, for "Remove"; null until read. */
  let installedUseCases = $state<InstalledUseCasesByStack | null>(null);
  const tracker = new ServiceActionTracker({
    refresh: () => refreshRegistryQuietly(),
    reading: (serviceId) => applicationReading(canonicalServices, serviceId),
  });
  let servicesPageActive = false;
  let statusFilter = $state<string>("all");
  let adoptionService = $state<CanonicalService | null>(null);
  let releaseAdoption = $state(false);
  /** "Stack it" of an unmanaged container, or an action on its kept original. */
  let stackIt = $state<{
    service: CanonicalService;
    mode: "stack" | "restore_original" | "release_original";
  } | null>(null);
  let selectedKitDeploymentId = $state("");
  let selectedServerId = $state("");

  // Views, deep-linked as `?tab=`: all services (default), the placement
  // board (`servers`) and the installed use cases (`use-cases`).
  type ServicesTab = "services" | "servers" | "use-cases";
  const SERVICES_TABS: readonly ServicesTab[] = [
    "services",
    "servers",
    "use-cases",
  ];
  function servicesTabFrom(value: string | null): ServicesTab {
    return SERVICES_TABS.includes(value as ServicesTab)
      ? (value as ServicesTab)
      : "services";
  }
  // A navigation (the Services flyout, a back link) selects its view; the
  // switch below overrides it and updates the address without a navigation.
  let activeTab = $derived<ServicesTab>(
    servicesTabFrom(page.url.searchParams.get("tab")),
  );

  function setActiveTab(next: string) {
    activeTab = servicesTabFrom(next);
    const url = new URL(location.href);
    if (activeTab === "services") url.searchParams.delete("tab");
    else url.searchParams.set("tab", activeTab);
    replaceState(url, {});
  }

  // Only the page head differs below the shell's phone breakpoint (48rem):
  // the view switch is one row under the title. Everything below the head is
  // the same at every width.
  const wide = new MediaQuery("min-width: 48rem");
  // Service detail sheet — driven by ?service={id} shallow routing so it
  // deep-links, the back button closes it, and board state survives.
  let detailTab = $state<ServiceDetailTab>("overview");
  /**
   * The sheet's own state, kept in step with the URL rather than derived from
   * it: `page.url` does not follow a shallow `pushState` in this SvelteKit
   * version, so a derivation off it renders a deep link correctly and then
   * never reacts to a click. Open/close set this directly and popstate re-reads
   * the address bar, so deep link, click and back all agree.
   */
  let detailServiceId = $state<string | null>(null);

  function serviceIdFromLocation(): string | null {
    if (typeof location === "undefined") return null;
    return new URL(location.href).searchParams.get("service");
  }

  /** `?service=<id>&sheet=logs` deep-links straight into one sheet tab. */
  function sheetTabFromLocation(): ServiceDetailTab {
    if (typeof location === "undefined") return "overview";
    const sheet = new URL(location.href).searchParams.get("sheet");
    return sheet === "activity" || sheet === "logs" || sheet === "operations"
      ? sheet
      : "overview";
  }

  // The container terminal is a chunk of its own, fetched when first opened.
  const loadTerminalModal = () =>
    import("#lib/components/server-access/ServerTerminalModal.svelte");
  /** The open container terminal: one managed service container on its server. */
  let containerTerminal = $state<{
    serverId: string;
    serverName: string;
    container: string;
  } | null>(null);
  let serverAccessById = $state<
    Record<string, ServerAccess | "loading" | "error">
  >({});

  function ensureServerAccess(serverId: string) {
    if (!serverId || serverAccessById[serverId]) return;
    serverAccessById = { ...serverAccessById, [serverId]: "loading" };
    getServerAccess(serverId)
      .then((access) => {
        if (!servicesPageActive) return;
        serverAccessById = { ...serverAccessById, [serverId]: access };
      })
      .catch(() => {
        if (!servicesPageActive) return;
        serverAccessById = { ...serverAccessById, [serverId]: "error" };
      });
  }

  async function openContainerTerminal(
    runtime: CanonicalService,
    serverName: string,
  ) {
    const target = containerTerminalTarget(runtime);
    if (!target) return;
    const cached = serverAccessById[target.serverId];
    let access: ServerAccess | null =
      cached && typeof cached === "object" ? cached : null;
    if (!access) {
      try {
        access = await getServerAccess(target.serverId);
        if (servicesPageActive) {
          serverAccessById = { ...serverAccessById, [target.serverId]: access };
        }
      } catch {
        // Nothing is cached: one failed read must not turn the server's
        // terminal off for the sheet and for the next attempt.
        actionError = tr("ui.appSheet.terminalOpenFailed");
        return;
      }
    }
    // With the Guard terminal shown, the service's own fact decides; before,
    // the server's application terminal.
    const opens = terminalFactsShown($featureFlags)
      ? access.application_terminal.available &&
        runtime.terminal?.available === true
      : access.application_terminal.available;
    if (!opens) {
      actionError = tr("ui.appSheet.terminalOpenFailed");
      return;
    }
    containerTerminal = { ...target, serverName };
  }

  /**
   * An application's address and its container are one service. A link that
   * still names the address opens that service.
   */
  function followJoinedAddress() {
    if (!servicesPageActive) return;
    const url = new URL(location.href);
    const id = url.searchParams.get("service");
    if (!id || canonicalServices.some((service) => service.id === id)) return;
    const joined = canonicalServices.find(
      (service) => service.provenance.address_service_id === id,
    );
    if (!joined) return;
    url.searchParams.set("service", joined.id);
    replaceState(url, {});
    detailServiceId = joined.id;
  }

  /**
   * `?service=<id>&terminal=1` opens the service sheet with the container
   * terminal: the link kombify Cloud's service card uses.
   */
  function openTerminalFromLocation() {
    if (!servicesPageActive) return;
    const url = new URL(location.href);
    if (url.searchParams.get("terminal") !== "1") return;
    const row = runtimeServiceRows.find(
      (candidate) => candidate.id === url.searchParams.get("service"),
    );
    url.searchParams.delete("terminal");
    replaceState(url, {});
    if (row) void openContainerTerminal(row.runtime, row.runtimeTargetName);
  }

  /** `?service=<id>&adopt=1` opens "Stack it" for an observed component. */
  function openAdoptionFromLocation() {
    if (!servicesPageActive) return;
    const url = new URL(location.href);
    if (url.searchParams.get("adopt") !== "1") return;
    const target = canonicalServices.find(
      (service) => service.id === url.searchParams.get("service"),
    );
    url.searchParams.delete("adopt");
    replaceState(url, {});
    if (target?.allowed_actions.includes("adopt")) {
      openAdoptionDialog(target, false);
    }
  }

  /**
   * `?service=<id>&move=1`, `&remove=1` and `&release=1` run an action of the
   * application sheet from another screen (Dashboard, Apps): this page hosts
   * its dialogs and knows why one is refused.
   */
  function openApplicationActionFromLocation() {
    if (!servicesPageActive) return;
    const url = new URL(location.href);
    const id = url.searchParams.get("service");
    const wanted = (["move", "remove", "release"] as const).find(
      (name) => url.searchParams.get(name) === "1",
    );
    if (!wanted) return;
    for (const name of ["move", "remove", "release"]) {
      url.searchParams.delete(name);
    }
    replaceState(url, {});
    const service = registry.services.find((candidate) => candidate.id === id);
    if (wanted === "release") {
      const target = canonicalServices.find(
        (candidate) =>
          candidate.id === id && candidate.adoption?.release_available,
      );
      if (target) openAdoptionDialog(target, true);
      else actionError = tr("ui.appSheet.reason.takeOut");
      return;
    }
    if (!service) {
      actionError = tr("ui.appSheet.reason.unavailable");
      return;
    }
    if (wanted === "move") {
      const reason = moveUnavailableReason(service);
      if (reason) actionError = reason;
      else openMigration(service);
      return;
    }
    const removal = removalFor(service);
    if (removal.disabledReason) actionError = removal.disabledReason;
    else if (removal.href) void goto(removal.href);
  }

  function syncServiceSheetFromLocation() {
    detailServiceId = serviceIdFromLocation();
    detailTab = sheetTabFromLocation();
  }

  function openServiceSheet(
    serviceId: string,
    tab: ServiceDetailTab = "overview",
  ) {
    detailTab = tab;
    detailServiceId = serviceId;
    const url = new URL(page.url.href);
    url.searchParams.set("service", serviceId);
    pushState(url, {});
  }

  function closeServiceSheet() {
    if (!detailServiceId) return;
    detailServiceId = null;
    const url = new URL(page.url.href);
    url.searchParams.delete("service");
    url.searchParams.delete("sheet");
    pushState(url, {});
  }

  function openAdoptionDialog(service: CanonicalService, release: boolean) {
    closeServiceSheet();
    // Every unmanaged container except Home Assistant (in place) is stacked
    // as an own application.
    if (!release && service.adoption?.stack_it) {
      stackIt = { service, mode: "stack" };
      return;
    }
    adoptionService = service;
    releaseAdoption = release;
  }

  function openStackedOriginal(
    service: CanonicalService,
    mode: "restore_original" | "release_original",
  ) {
    closeServiceSheet();
    stackIt = { service, mode };
  }

  function closeStackIt() {
    const service = stackIt?.service;
    stackIt = null;
    if (service) openServiceSheet(service.id, "operations");
  }

  function closeAdoptionDialog() {
    const service = adoptionService;
    adoptionService = null;
    if (service) openServiceSheet(service.id, "operations");
  }

  /**
   * Owner approval is a real gate, not an implied checkbox: every governed
   * mutation asks before the POST creates its governed action card.
   */
  async function requestServiceAction(
    service: CanonicalService,
    action: GovernedServiceAction,
  ) {
    actionError = null;
    if (action === "logs") openServiceSheet(service.id, "logs");
    const error = await runComponentAction(tracker, service, action);
    if (error) actionError = error;
  }

  function cardActionsForRuntime(
    runtime: CanonicalService,
    accessUrl: string | undefined,
  ): ServiceCardAction[] {
    return componentCardActions(runtime, tracker, {
      onAction: (action) => void requestServiceAction(runtime, action),
      onAdopt: () => openAdoptionDialog(runtime, false),
      onOpen: accessUrl ? () => openServiceUrl({ url: accessUrl }) : undefined,
      onDetails: () => openServiceSheet(runtime.id),
    });
  }

  async function requestApplicationAction(
    application: ServiceApplication,
    action: ApplicationAction,
  ) {
    actionError = null;
    const error = await runApplicationAction(tracker, application, action);
    if (error) actionError = error;
  }

  function cardActionsForApplication(
    application: ServiceApplication,
  ): ServiceCardAction[] {
    return applicationCardActions(application, tracker, {
      onLogs: (target) => void requestServiceAction(target, "logs"),
      onRun: (action) => void requestApplicationAction(application, action),
      onAdopt: (target) => openAdoptionDialog(target, false),
      onOpen: (url) => openServiceUrl({ url }),
      // The details action opens the same sheet as the board and the
      // Dashboard; the card's name stays the link to the full page.
      onDetails: () => {
        // Only a component the sheet can show opens it; otherwise the click
        // still reaches the application page.
        const component = application.components.find(
          (candidate) =>
            runtimeServiceRows.some((row) => row.id === candidate.id) ||
            registry.services.some((service) => service.id === candidate.id),
        );
        if (component) openServiceSheet(component.id);
        else
          void goto(
            `/services/${encodeURIComponent(application.application_id)}`,
          );
      },
    });
  }

  // Native moves started on the Placement Board, keyed by source StackKit
  // and workload. The card presentation is bound to the accepted job; a
  // generic service status alone never turns a card into "moving".
  interface BoardMove {
    stackId: string;
    jobId: string;
    serviceIds: string[];
    job?: JobDetail;
    statusUnavailable: boolean;
  }
  let boardMoves = $state<Record<string, BoardMove>>({});
  let moveSource = $state<RegistryService | null>(null);
  let moveTarget = $state<RegistryServer | null>(null);
  let moveSubmitting = $state(false);
  let moveFailure = $state<string | null>(null);
  let moveFailureKey = $state<MessageKey>("applicationMove.failed");
  // "Start it here again" per move job: a request in flight, and the line a
  // failed request leaves on the card until the next registry read.
  let unwindSubmitting = $state<Record<string, boolean>>({});
  let unwindFailures = $state<Record<string, MessageKey>>({});
  let cockpitState = $state<CockpitRefreshState>({
    snapshot: null,
    stackId: "",
    stale: false,
    error: null,
    generation: 0,
  });
  const cockpitStale = $derived(cockpitState.stale);
  const cockpitError = $derived(cockpitState.error);
  const activeCockpit = $derived(
    cockpitState.snapshot?.kit_deployment_id === selectedKitDeploymentId
      ? cockpitState.snapshot
      : null,
  );

  onMount(() => {
    servicesPageActive = true;
    tracker.start();
    const params = new URLSearchParams(window.location.search);
    const kitDeploymentId = params.get("kit_deployment_id");
    if (kitDeploymentId) selectedKitDeploymentId = kitDeploymentId;
    syncServiceSheetFromLocation();
    window.addEventListener("popstate", syncServiceSheetFromLocation);
    void loadServicesPage().then(() => {
      followJoinedAddress();
      openAdoptionFromLocation();
      openTerminalFromLocation();
      openApplicationActionFromLocation();
    });
    const interval = setInterval(() => {
      if (hasActiveMigrations()) {
        void pollBoardMoves();
        if (!registryRefresh) void refreshRegistryQuietly();
      }
      if (tracker.hasActiveJobs() || tracker.hasConverging()) {
        void tracker.tick();
      }
    }, 3000);
    return () => {
      servicesPageActive = false;
      tracker.stop();
      window.removeEventListener("popstate", syncServiceSheetFromLocation);
      clearInterval(interval);
    };
  });

  interface RuntimeServiceRow extends ServiceListItem {
    runtime: CanonicalService;
    /** Where the service opens, when it has a reachable http(s) address. */
    accessUrl?: string;
    registry?: RegistryService;
    runtimeTargetName: string;
  }

  function label(value?: string): string {
    return stateLabel(value);
  }

  function registryServiceForRuntime(
    runtime: CanonicalService,
  ): RegistryService | undefined {
    return registry.services.find((service) => service.id === runtime.id);
  }

  const placementContext = $derived({
    servers: registry.servers,
    kitDeployments: registry.kit_deployments,
  });

  const PLACEMENT_KEYS: Record<ServicePlacement, MessageKey> = {
    cloud: "ui.services.placement.cloud",
    local: "ui.services.placement.local",
    managed: "ui.services.placement.managed",
    serverless: "ui.services.placement.managed",
    unknown: "ui.services.placement.unknown",
  };

  function runtimeServicePlacement(
    runtime: CanonicalService,
    service?: RegistryService,
  ): ServicePlacement {
    return runtimePlacement(runtime, service, placementContext);
  }

  function hasPersistedMigration(service?: RegistryService): boolean {
    return serviceHasActiveMigration({
      migration_status: service?.migration_status,
    });
  }

  function boardMoveFor(serviceId: string | undefined): BoardMove | undefined {
    if (!serviceId) return undefined;
    return Object.values(boardMoves).find((move) =>
      move.serviceIds.includes(serviceId),
    );
  }

  function hasTrackedMigration(serviceId: string): boolean {
    const move = boardMoveFor(serviceId);
    return Boolean(move && !moveJobTerminal(move.job));
  }

  const runtimeServiceRows = $derived.by<RuntimeServiceRow[]>(() =>
    canonicalServices.map((runtime) => {
      const service = registryServiceForRuntime(runtime);
      const server = registry.servers.find(
        (candidate) => candidate.id === runtime.server_id,
      );
      const runtimeState = componentState(runtime);
      const placement = runtimeServicePlacement(runtime, service);
      const cardPlacement: ServicePlacement = placement;
      const management = runtime.management_state;
      const migration =
        hasPersistedMigration(service) || hasTrackedMigration(runtime.id);
      const runtimeTargetId =
        runtime.target_kind === "managed_workload"
          ? runtime.placement.managed_target_ref || "managed-workload:unknown"
          : runtime.server_id || "runtime-target:unknown";
      const needsAttention = [
        "error",
        "failed",
        "unhealthy",
        "offline",
        "unknown",
      ].includes(runtimeState.toLowerCase());
      const cardSource = {
        ...service,
        name: runtime.name,
        display_name: service?.display_name || runtime.name,
        type: service?.type || runtime.service_key,
        status: runtimeState,
        health_reason_code: runtime.health.reason_code,
        management_state: runtime.management_state,
        server_id: runtime.server_id,
        server_name: server?.name || service?.server_name,
        placement: cardPlacement,
        operation_state: migration ? "running" : undefined,
      };
      // A component keeps its own recognition: the viewer's logo override
      // belongs to the application, not to each of its parts.
      const runtimeLogoDomain = serviceCardLogoDomain(
        runtime.catalog,
        runtime.application_key,
        runtime.service_key,
        runtime.application_display_name,
        service?.display_name || runtime.name,
      );
      const accessUrl =
        service?.url && serviceAccessEnabled(service)
          ? service.url
          : typeof runtime.access.url === "string"
            ? runtime.access.url
            : undefined;
      return {
        id: runtime.id,
        name: service?.display_name || runtime.name,
        meta:
          management === "observed"
            ? tr("ui.services.discoveredOn", {
                name:
                  server?.name ||
                  runtime.server_id ||
                  tr("ui.services.thisHomelab"),
              })
            : `${service?.type || runtime.service_key || tr("ui.services.serviceFallback")} · ${tr(PLACEMENT_KEYS[placement])}`,
        placement: cardPlacement,
        status: resolveServiceCardStatus(cardSource),
        statusLabel: label(runtimeState),
        statusMessage:
          resolveServiceCardStatusMessage(cardSource) ??
          serviceCardVersionNotice(runtime.version),
        runtimeTargetId,
        targetKind: runtime.target_kind,
        targetLabel:
          runtime.target_kind === "managed_workload"
            ? runtime.placement.provider_id ||
              tr("ui.services.managedProviderTarget")
            : server?.name ||
              runtime.server_id ||
              tr("ui.services.placementUnknown"),
        managementLabel:
          management === "managed"
            ? tr("ui.services.stacked")
            : management === "observed"
              ? tr("ui.services.unstacked")
              : tr("ui.services.ownershipUnknown"),
        workflowLabel: migration
          ? label(service?.migration_status || "in_progress")
          : undefined,
        freshnessLabel: label(runtime.placement.freshness.state),
        sourceLabel: runtime.source || undefined,
        details: tr("ui.services.desiredObserved", {
          desired: stateLabel(runtime.desired_state),
          observed: stateLabel(runtime.observed_state),
        }),
        logoDomain: runtimeLogoDomain,
        logoSrc: serviceCardLogoSrc(runtimeLogoDomain, {
          catalog: runtime.catalog,
        }),
        version: serviceCardVersion(runtime.version),
        update: serviceCardUpdate(runtime.version),
        updateClass: serviceCardUpdateClass(runtime.version),
        locked: serviceIsLocked(runtime.mutation_lock),
        lockedReason: serviceLockReason(runtime.mutation_lock),
        attention: needsAttention || migration,
        actions: cardActionsForRuntime(runtime, accessUrl),
        accessUrl: serviceOpenUrl({ open_url: accessUrl }),
        desiredState: runtime.desired_state
          ? stateLabel(runtime.desired_state)
          : undefined,
        observedState: runtime.observed_state
          ? stateLabel(runtime.observed_state)
          : undefined,
        runtime,
        registry: service,
        runtimeTargetName:
          server?.name || service?.server_name || runtimeTargetId,
      };
    }),
  );

  const canonicalById = $derived(
    new Map(canonicalServices.map((service) => [service.id, service])),
  );

  const detailRow = $derived(
    detailServiceId
      ? runtimeServiceRows.find((row) => row.id === detailServiceId)
      : undefined,
  );
  /** Stack it state of the open row: its kept original, when stacked. */
  const detailStackIt = $derived(detailRow?.runtime.adoption?.stack_it);
  const detailApplication = $derived(
    detailRow
      ? serviceApplications.find((application) =>
          application.components.some(
            (component) => component.id === detailRow.runtime.id,
          ),
        )
      : undefined,
  );
  /** Every component of the opened application. */
  const detailMembers = $derived<CanonicalService[]>(
    detailApplication?.components ??
      (detailRow ? [detailRow.runtime] : []),
  );
  /** Board rows may reference registry services without a canonical row yet. */
  const detailRegistryService = $derived(
    detailServiceId
      ? (detailRow?.registry ??
          registry.services.find((service) => service.id === detailServiceId))
      : undefined,
  );
  /** The canonical runtime row, which is where the owner guardrail lives. */
  const detailRuntimeService = $derived(detailRow?.runtime);
  const detailTerminal = $derived(
    detailRuntimeService ? containerTerminalTarget(detailRuntimeService) : null,
  );
  $effect(() => {
    if (detailOpen && detailTerminal) {
      ensureServerAccess(detailTerminal.serverId);
    }
  });
  const detailOpen = $derived(
    Boolean(detailServiceId && (detailRow || detailRegistryService)),
  );

  const filteredRuntimeServiceRows = $derived(
    statusFilter === "all"
      ? runtimeServiceRows
      : statusFilter === "observed"
        ? runtimeServiceRows.filter(
            (service) => service.runtime.management_state === "observed",
          )
        : statusFilter === "running"
          ? runtimeServiceRows.filter((service) =>
              ["running", "healthy", "reachable"].includes(
                componentState(service.runtime).toLowerCase(),
              ),
            )
          : statusFilter === "pending"
            ? runtimeServiceRows.filter((service) =>
                ["pending", "adopting", "starting"].includes(
                  (service.runtime.observed_state || "").toLowerCase(),
                ),
              )
            : runtimeServiceRows.filter((service) =>
                ["error", "failed", "unhealthy", "offline"].includes(
                  componentState(service.runtime).toLowerCase(),
                ),
              ),
  );

  const runtimeServiceGroups = $derived.by<ServiceListGroup[]>(() => {
    const groups = new Map<string, ServiceListGroup>();
    for (const service of filteredRuntimeServiceRows) {
      const existing = groups.get(service.runtimeTargetId);
      if (existing) {
        existing.items.push(service);
        continue;
      }
      const server = registry.servers.find(
        (candidate) => candidate.id === service.runtimeTargetId,
      );
      groups.set(service.runtimeTargetId, {
        id: service.runtimeTargetId,
        name: server?.name || service.runtimeTargetName,
        targetKind: service.targetKind,
        meta: server
          ? `${serverRoleName(server.role)} · ${server.hostname || server.id}`
          : service.targetKind === "managed_workload"
            ? tr("ui.services.managedProviderTarget")
            : tr("ui.services.runtimeTarget"),
        items: [service],
      });
    }
    return Array.from(groups.values())
      .map((group) => ({
        ...group,
        items: group.items.sort(
          (left, right) =>
            Number(Boolean(right.attention)) -
              Number(Boolean(left.attention)) ||
            left.name.localeCompare(right.name),
        ),
      }))
      .sort((left, right) => left.name.localeCompare(right.name));
  });

  const RUNNING_STATES = ["healthy", "running", "reachable"];
  const PENDING_STATES = ["pending", "unknown", "adopting", "starting"];
  const ERROR_STATES = ["degraded", "error", "failed", "unhealthy", "offline"];

  function applicationMatchesFilter(application: ServiceApplication): boolean {
    const status = application.status.toLowerCase();
    switch (statusFilter) {
      case "all":
        return true;
      case "running":
        return RUNNING_STATES.includes(status);
      case "pending":
        return PENDING_STATES.includes(status);
      case "observed":
        return ["observed", "mixed"].includes(
          applicationOwnership(application),
        );
      case "error":
        return ERROR_STATES.includes(status);
      default:
        return status === statusFilter;
    }
  }

  const applicationRows = $derived.by<ServiceListItem[]>(() =>
    serviceApplications
      .filter((application) => !application.system)
      .filter(applicationMatchesFilter)
      .map((application) => {
        const server = registry.servers.find(
          (candidate) => candidate.id === application.server_id,
        );
        const version = applicationVersion(application);
        const ownership = applicationOwnership(application);
        const logo = serviceCardLogo(
          application.catalog ?? application.components[0]?.catalog,
          application.application_key,
          [application.application_key, application.display_name],
        );
        const status = resolveServiceCardStatus({ status: application.status });
        const actions = cardActionsForApplication(application);
        const stackable = actions.some((action) => action.id === "adopt");
        const lockedComponent = application.components.find((component) =>
          serviceIsLocked(component.mutation_lock),
        );
        return {
          id: application.application_id,
          name: application.display_name,
          meta: `${trn("ui.services.componentCount", application.components.length)} · ${server?.name || application.server_id}`,
          address: application.access.address,
          addressUnavailableReason: application.access.address
            ? undefined
            : application.access.reason
              ? label(application.access.reason)
              : tr("ui.serviceCards.noAddress"),
          detailsHref: `/services/${encodeURIComponent(application.application_id)}`,
          placement: applicationPlacement(
            application,
            placementContext,
            registryServiceForRuntime,
          ),
          status,
          statusLabel: label(application.status),
          // The Stack-it strip carries its own hint, and an error strip must
          // not wear an address note.
          statusMessage:
            application.access.kind === "internal" &&
            !stackable &&
            status !== "error"
              ? tr("ui.services.internalAddressOnlyOpenIt")
              : serviceCardVersionNotice(version),
          // Only the exception is captioned: an app of the homelab needs no label.
          managementLabel:
            ownership === "managed"
              ? undefined
              : ownership === "observed"
                ? tr("ui.services.unstacked")
                : ownership === "mixed"
                  ? tr("ui.serviceCards.ownershipMixed")
                  : undefined,
          runtimeTargetId: application.server_id,
          targetKind: "server",
          targetLabel: server?.name || application.server_id,
          freshnessLabel:
            application.observed_at || tr("ui.serviceCards.notObserved"),
          logoDomain: logo.domain,
          logoSrc: logo.src,
          version: serviceCardVersion(version),
          update: serviceCardUpdate(version),
          updateClass: serviceCardUpdateClass(version),
          locked: applicationLocked(application),
          lockedReason: serviceLockReason(lockedComponent?.mutation_lock),
          actions,
        } satisfies ServiceListItem;
      }),
  );

  const applicationById = $derived.by(
    () =>
      new Map(
        serviceApplications.map((application) => [
          application.application_id,
          application,
        ]),
      ),
  );

  const applicationGroups = $derived.by<ServiceListGroup[]>(() => {
    const groups = new Map<string, ServiceListGroup>();
    for (const application of applicationRows) {
      const server = registry.servers.find(
        (candidate) => candidate.id === application.runtimeTargetId,
      );
      const group = groups.get(application.runtimeTargetId) || {
        id: application.runtimeTargetId,
        name: server?.name || application.runtimeTargetId,
        meta: server?.hostname || tr("ui.services.nodeBoundApplications"),
        targetKind: "server",
        items: [],
      };
      group.items.push(application);
      groups.set(application.runtimeTargetId, group);
    }
    return Array.from(groups.values());
  });

  /**
   * Rows of no application, per server: the containers, and the units of the
   * operating system behind one line of their own.
   */
  const systemServices = $derived.by(() => {
    // A component of a listed application belongs to that application card,
    // never to the system list; only unclassified technical rows land here.
    const applicationComponentIds = new Set(
      serviceApplications
        .filter((application) => !application.system)
        .flatMap((application) =>
          application.components.map((component) => component.id),
        ),
    );
    const pick = (hostUnits: boolean): ServiceListGroup[] =>
      runtimeServiceGroups
        .map((group) => ({
          ...group,
          items: group.items.filter((item) => {
            const runtime = canonicalById.get(item.id);
            return (
              runtime !== undefined &&
              !applicationComponentIds.has(item.id) &&
              (runtime.application_key === "system" ||
                runtime.management_state === "observed") &&
              isHostUnit(runtime) === hostUnits
            );
          }),
        }))
        .filter((group) => group.items.length > 0);
    // A unit of the operating system stays what it is: no "not in your homelab
    // yet", and nothing to add.
    const hostUnits = pick(true).map((group) => ({
      ...group,
      items: group.items.map((item) => ({
        ...item,
        managementLabel: undefined,
        actions: item.actions?.filter((action) => action.id !== "adopt"),
      })),
    }));
    const units = hostUnits.flatMap((group) => group.items);
    return {
      containers: pick(false),
      hostUnits,
      hostUnitCount: units.length,
      hostUnitsFailing: units.filter((item) =>
        ["error", "degraded"].includes(item.status),
      ).length,
    };
  });

  const applicationSummary = $derived(() => {
    const applications = serviceApplications.filter((item) => !item.system);
    const statusOf = (item: ServiceApplication) => item.status.toLowerCase();
    return {
      total: applications.length,
      running: applications.filter((item) =>
        RUNNING_STATES.includes(statusOf(item)),
      ).length,
      pending: applications.filter((item) =>
        PENDING_STATES.includes(statusOf(item)),
      ).length,
      observed: applications.filter((item) =>
        ["observed", "mixed"].includes(applicationOwnership(item)),
      ).length,
      error: applications.filter((item) =>
        ERROR_STATES.includes(statusOf(item)),
      ).length,
    };
  });

  $effect(() => {
    const selectedServer = registry.servers.find(
      (server) => server.id === selectedServerId,
    );
    const targetServer =
      selectedServer ??
      registry.servers.find(
        (server) => server.kit_deployment_id === selectedKitDeploymentId,
      ) ??
      registry.servers[0];
    selectedServerId = targetServer?.id ?? "";
    selectedKitDeploymentId =
      targetServer?.kit_deployment_id ?? registry.kit_deployments[0]?.id ?? "";
  });

  $effect(() => {
    if (
      selectedKitDeploymentId &&
      selectedKitDeploymentId !== cockpitState.stackId
    ) {
      void loadCockpit(selectedKitDeploymentId);
    }
  });

  async function loadRegistryManagement() {
    loading = true;
    registryError = null;
    try {
      registry = await listServiceRegistry();
    } catch (err) {
      registryError =
        err instanceof Error
          ? err.message
          : tr("ui.services.serviceRegistryCouldNotBe");
    } finally {
      loading = false;
    }
  }

  async function loadInventory() {
    inventoryLoading = true;
    inventoryError = null;
    try {
      const [services, applications] = await Promise.all([
        listCanonicalServicesReport(),
        listServiceApplicationsReport(),
      ]);
      canonicalServices = services.items;
      serviceApplications = applications.items;
      inventoryRejected = [...services.rejected, ...applications.rejected];
    } catch (err) {
      inventoryError =
        err instanceof Error
          ? err.message
          : tr("ui.services.runtimeInventoryCouldNotBe");
    } finally {
      inventoryLoading = false;
    }
  }

  /** Never fails the page: without it the columns keep their bare header. */
  async function loadCanonicalServers() {
    try {
      canonicalServers = await listCanonicalServers();
    } catch {
      canonicalServers = [];
    }
  }

  async function loadServicesPage() {
    await Promise.allSettled([
      loadRegistryManagement(),
      loadInventory(),
      loadCanonicalServers(),
    ]);
    void loadUseCaseOwners();
  }

  /** Never fails the page: without it "Remove" opens the remove flow unselected. */
  async function loadUseCaseOwners() {
    const stackIds = [
      ...registry.kit_deployments.map((deployment) => deployment.id),
      ...serviceApplications.map((application) => application.kit_deployment_id),
    ];
    if (stackIds.length === 0) return;
    const next = await loadInstalledUseCases(stackIds);
    if (servicesPageActive) installedUseCases = next;
  }

  function canonicalFor(server: RegistryServer): CanonicalServer | undefined {
    return (
      canonicalServers.find((canonical) => canonical.id === server.id) ??
      (server.worker_id
        ? canonicalServers.find(
            (canonical) => canonical.worker_id === server.worker_id,
          )
        : undefined)
    );
  }

  /** Move and unwind job ids a registry read reports pending or running. */
  function activeMoveJobs(payload: { services: RegistryService[] }): string[] {
    return payload.services.flatMap((service) => {
      const status = service.move_status;
      if (!status) return [];
      return [
        ...(["pending", "running"].includes(status.job_state)
          ? [status.job_id]
          : []),
        ...(status.unwind_job_id &&
        ["pending", "running"].includes(status.unwind_job_state ?? "")
          ? [status.unwind_job_id]
          : []),
      ];
    });
  }

  // Registry reads run one at a time. A trigger while one runs queues one more
  // read after it; a local change of `registry` (registryChanges) during a
  // read discards that read's answer, which predates the change.
  let registryRefresh: Promise<void> | null = null;
  let registryRefreshAgain = false;
  let registryChanges = 0;

  function refreshRegistryQuietly(): Promise<void> {
    registryRefreshAgain = true;
    registryRefresh ??= (async () => {
      try {
        while (registryRefreshAgain && servicesPageActive) {
          registryRefreshAgain = false;
          await readRegistryOnce();
        }
      } finally {
        registryRefresh = null;
      }
    })();
    return registryRefresh;
  }

  /**
   * Once the server shows a move it is the only source for it: a move started
   * on this page is forgotten when a read shows its job ended (an unwind
   * then shows through move_status alone), or shows a
   * newer move of one of its applications. A move the registry never shows
   * (preflight_failed, a failure before any checkpoint; APPLICATION-MOVE-
   * UNWIND.md section 10) keeps its local outcome until the next move of that
   * application or a reload.
   */
  function forgetReportedBoardMoves(next: ServiceRegistryPayload) {
    const shownBy = new Map(
      next.services.flatMap((service) =>
        service.id && service.move_status
          ? [[service.id, service.move_status] as const]
          : [],
      ),
    );
    const kept = Object.fromEntries(
      Object.entries(boardMoves).filter(([, move]) =>
        move.serviceIds.every((id) => {
          const shown = shownBy.get(id);
          if (!shown) return true;
          return (
            shown.job_id === move.jobId &&
            ["pending", "running"].includes(shown.job_state)
          );
        }),
      ),
    );
    if (Object.keys(kept).length !== Object.keys(boardMoves).length) {
      boardMoves = kept;
    }
  }

  async function readRegistryOnce() {
    const changesAtStart = registryChanges;
    const registryRead = listServiceRegistry()
      .then(async (nextRegistry) => {
        if (!servicesPageActive) return;
        if (registryChanges !== changesAtStart) {
          registryRefreshAgain = true;
          return;
        }
        const after = activeMoveJobs(nextRegistry);
        const ended = activeMoveJobs(registry).some(
          (job) => !after.includes(job),
        );
        registry = nextRegistry;
        unwindFailures = {};
        forgetReportedBoardMoves(nextRegistry);
        // A move or unwind job ended since the last read: read once more, so
        // the board shows what the end changed (APPLICATION-MOVE-UNWIND.md
        // section 10).
        if (ended) registryRefreshAgain = true;
        if (selectedKitDeploymentId) {
          await loadCockpit(selectedKitDeploymentId);
        }
      })
      .catch(() => undefined);
    const inventoryRefresh = Promise.all([
      listCanonicalServicesReport(),
      listServiceApplicationsReport(),
    ])
      .then(([nextServices, nextApplications]) => {
        if (!servicesPageActive) return;
        canonicalServices = nextServices.items;
        serviceApplications = nextApplications.items;
        inventoryRejected = [
          ...nextServices.rejected,
          ...nextApplications.rejected,
        ];
      })
      .catch(() => undefined);
    await Promise.allSettled([registryRead, inventoryRefresh]);
    // Keep each last-known-good surface independently; the next manual load can
    // surface an error without letting a legacy registry failure hide Inventory.
  }

  async function loadCockpit(stackId: string) {
    const started = beginCockpitRefresh(cockpitState, stackId);
    cockpitState = started.state;
    try {
      const nextCockpit = await getMonitoringCockpit(stackId);
      const activeServerIDs = new Set(
        registry.servers
          .filter((server) => server.kit_deployment_id === stackId)
          .map((server) => server.id),
      );
      cockpitState = applyCockpitRefreshSuccess(
        cockpitState,
        started.request,
        nextCockpit,
        activeServerIDs,
      );
    } catch (err) {
      cockpitState = applyCockpitRefreshError(
        cockpitState,
        started.request,
        err,
      );
    }
  }

  function getServerCapacity(server: RegistryServer): ServerCapacity {
    return serverCapacity(
      cockpitServerFor(activeCockpit?.servers ?? [], server),
    );
  }

  function applicationLabel(service: RegistryService | null): string {
    return (
      // "System" is the group of what belongs to no application, not a name.
      (service?.application_key === "system" ? "" : service?.application_name) ||
      service?.display_name ||
      tr("ui.services.application")
    );
  }

  function serviceCardStatus(service: RegistryService): ServiceStatusKind {
    // The row speaks for its application: a failing part shows, and an address
    // nobody could measure does not hide what the containers report.
    const application = applicationOf(service.id)?.status.toLowerCase();
    return resolveServiceCardStatus({
      ...service,
      status:
        application &&
        (service.status === "unknown" || ERROR_STATES.includes(application))
          ? application
          : service.status,
      operation_state: isServiceMigrating(service.id)
        ? service.migration_status || "queued"
        : undefined,
    });
  }

  /** The application a row stands for; none for services of no application. */
  function applicationOf(
    serviceId: string | undefined,
  ): ServiceApplication | undefined {
    return serviceApplications.find(
      (application) =>
        !application.system &&
        application.components.some((component) => component.id === serviceId),
    );
  }

  function serviceAccessEnabled(service: RegistryService): boolean {
    return serviceAccessEnabledFor(service, isServiceMigrating(service.id));
  }

  /**
   * A new move starts only from an application without a shown move, or one
   * whose move ended moved or aborted.
   */
  function moveStatusAllowsMove(service: RegistryService): boolean {
    const status = service.move_status;
    return (
      !status ||
      (!moveStatusActive(status) &&
        ["aborted", "moved"].includes(status.outcome_state ?? ""))
    );
  }

  /** The backend offers a move only where the relocation API can make it. */
  function canMoveApplication(service: RegistryService): boolean {
    return (
      Boolean(service.move?.destinations.length) &&
      moveStatusAllowsMove(service) &&
      !isServiceMigrating(service.id) &&
      moveTargetsFor(service).length > 0
    );
  }

  function moveTargetsFor(service: RegistryService): RegistryServer[] {
    return moveTargetsAmong(registry.servers, service);
  }

  function moveTargetLabel(server: RegistryServer): string {
    const stack = registry.kit_deployments.find(
      (deployment) => deployment.id === server.kit_deployment_id,
    );
    return tr("applicationMove.serverOption", {
      server: server.name,
      stack: stack?.name || server.kit_deployment_id,
    });
  }

  function openMigration(service: RegistryService, target?: RegistryServer) {
    const destination = target ?? moveTargetsFor(service)[0];
    if (!canMoveApplication(service) || !destination) return;
    moveSource = service;
    moveTarget = destination;
    moveFailure = null;
    actionError = null;
  }

  /** One "…" menu entry; a refused one stays listed, disabled, with its reason. */
  function rowAction(
    id: string,
    label: string,
    icon: EntityIcon,
    options: {
      onSelect?: () => void;
      href?: string;
      reason?: string;
      destructive?: boolean;
    },
  ): EntityAction {
    return {
      id,
      icon,
      label: options.reason
        ? tr("ui.services.actionUnavailable", {
            action: label,
            reason: options.reason,
          })
        : label,
      state: options.reason ? "disabled" : "ready",
      disabledReason: options.reason,
      onSelect: options.reason ? undefined : options.onSelect,
      href: options.reason ? undefined : options.href,
      destructive: options.destructive,
    };
  }

  /** Why "Move to…" is refused for this application, in the owner's words. */
  function moveUnavailableReason(service: RegistryService): string | undefined {
    if (canMoveApplication(service)) return undefined;
    if (isServiceMigrating(service.id)) return tr("applicationMove.running");
    if (!moveStatusAllowsMove(service)) return tr("ui.services.moveFinishFirst");
    const refusals = service.move?.ineligible_destinations ?? [];
    if (refusals.length > 0) {
      const codes = new Set(refusals.map((entry) => entry.code));
      return codes.size === 1
        ? moveIneligibleLabel(refusals[0]?.code ?? "")
        : tr("ui.services.moveNoServerFits");
    }
    return registry.servers.length > 1
      ? tr("ui.services.moveUnavailable")
      : tr("ui.services.moveNeedsServer");
  }

  /** What "Remove" does for this application: a link, or why it cannot. */
  function removalFor(service: RegistryService) {
    const runtime = canonicalServices.find(
      (candidate) => candidate.id === service.id,
    );
    const application = serviceApplications.find((candidate) =>
      candidate.components.some((component) => component.id === service.id),
    );
    return applicationRemoval({
      stackId: service.kit_deployment_id,
      identities: [
        service.move?.use_case,
        service.move?.workload_ref,
        service.application_key,
        runtime?.application_key,
        service.name,
      ],
      installed: installedUseCases,
      ownApplicationHref:
        runtime?.own_application && application
          ? `/services/${encodeURIComponent(application.application_id)}`
          : undefined,
    });
  }

  /** The one action list of an application, as this page can run it. */
  function appActionsFor(
    members: readonly CanonicalService[],
    service?: RegistryService,
  ): AppAction[] {
    const lead = members[0];
    if (!lead) return [];
    const removal = service ? removalFor(service) : undefined;
    const adoptable = members.find(
      (member) => member.allowed_actions.includes("adopt"),
    );
    const releasable = members.find(
      (member) => member.adoption?.release_available,
    );
    const terminalMember = members.find((member) => containerTerminalTarget(member));
    const access = terminalMember?.server_id
      ? serverAccessById[terminalMember.server_id]
      : undefined;
    const terminalReason = !terminalMember
      ? undefined
      : access === "error"
        ? tr("ui.serverAccessActions.terminalAccessIsUnavailable")
        : typeof access === "object" && !access.application_terminal.available
          ? terminalFactText(access.application_terminal.reason) ||
            tr("ui.serverAccessActions.terminalAccessIsUnavailable")
          : terminalFactsOn &&
              terminalMember.terminal &&
              !terminalMember.terminal.available
            ? terminalFactText(terminalMember.terminal.reason) ||
              tr("ui.serverAccessActions.terminalAccessIsUnavailable")
            : undefined;
    return applicationActions({
      members,
      tracker,
      handlers: {
        onResult: (failure) => (actionError = failure),
        onCopyFailed: () => (actionError = tr("ui.nodeRow.copyFailed")),
        terminal: terminalMember
          ? {
              reason: terminalReason,
              onSelect: () =>
                void openContainerTerminal(
                  terminalMember,
                  registry.servers.find(
                    (server) => server.id === terminalMember.server_id,
                  )?.name ?? terminalMember.server_id ?? "",
                ),
            }
          : undefined,
        move: {
          reason: service
            ? moveUnavailableReason(service)
            : tr("ui.appSheet.reason.unavailable"),
          onSelect: service
            ? () => {
                closeServiceSheet();
                openMigration(service);
              }
            : undefined,
        },
        remove: {
          reason: service
            ? removal?.disabledReason
            : tr("ui.appSheet.reason.unavailable"),
          href: removal?.href,
        },
        add: { onSelect: () => adoptable && openAdoptionDialog(adoptable, false) },
        takeOut: {
          onSelect: () => releasable && openAdoptionDialog(releasable, true),
        },
      },
    });
  }

  function placementCardFor(service: RegistryService): PlacementCard {
    const canMove = canMoveApplication(service);
    const runtime = canonicalServices.find(
      (candidate) => candidate.id === service.id,
    );
    const logo = serviceCardLogo(
      runtime?.catalog,
      service.application_key || runtime?.application_key,
      [
        service.application_key,
        service.application_name,
        service.display_name,
        service.name,
      ],
    );
    const removal = removalFor(service);
    const showDetails = () => {
      if (service.id) openServiceSheet(service.id);
    };
    return {
      key: service.id || `${service.kit_deployment_id}-${service.name}`,
      service,
      name: applicationLabel(service),
      logoUrl: logo.src,
      openHref: serviceAccessEnabled(service)
        ? serviceOpenUrl({ open_url: service.url })
        : undefined,
      status: serviceCardStatus(service),
      statusLabel: boardStatusLabel(service),
      canMove,
      moveTargetKeys: canMove
        ? moveTargetsFor(service).map(placementServerKey)
        : [],
      ineligibleByServerKey: ineligibleDestinationsByServer(service),
      migrating: isServiceMigrating(service.id),
      migrationMessage: getMigrationMessage(service.id),
      moveStatus: boardMoveStatus(service),
      menu: boardMenu(service, removal, showDetails),
      onDetails: showDetails,
    };
  }

  /**
   * The "…" menu of a board card: the application's one action list, Open
   * aside (the card itself opens), with Details after the power actions.
   */
  function boardMenu(
    service: RegistryService,
    removal: ReturnType<typeof removalFor>,
    showDetails: () => void,
  ): EntityAction[] {
    const runtime = canonicalServices.find(
      (candidate) => candidate.id === service.id,
    );
    const members =
      serviceApplications.find((candidate) =>
        candidate.components.some((component) => component.id === service.id),
      )?.components ?? (runtime ? [runtime] : []);
    const details = rowAction("details", tr("entity.app.details"), Info, {
      onSelect: showDetails,
    });
    if (members.length === 0) {
      return [
        rowAction("move", tr("ui.services.moveTo"), ArrowRightLeft, {
          reason: moveUnavailableReason(service),
          onSelect: () => openMigration(service),
        }),
        details,
        rowAction("remove", tr("ui.services.remove"), Trash2, {
          href: removal.href,
          reason: removal.disabledReason,
          destructive: true,
        }),
      ];
    }
    return [
      details,
      ...appActionsFor(members, service)
        .filter((action) => action.id !== "open" && action.id !== "logs")
        .map((action) =>
          rowAction(action.id, action.label, action.icon as unknown as EntityIcon, {
            reason: action.state === "disabled" ? action.disabledReason : undefined,
            onSelect: action.onSelect ? () => void action.onSelect?.() : undefined,
            href: action.href,
            destructive: action.destructive,
          }),
        ),
    ];
  }

  const placementColumns = $derived.by((): PlacementColumn[] =>
    registry.servers.map((server) => {
      const deployment = registry.kit_deployments.find(
        (candidate) => candidate.id === server.kit_deployment_id,
      );
      const canonical = canonicalFor(server);
      // The server says where it runs; the deployment only answers when the
      // server does not (one deployment can span a home and a cloud server).
      const placed = offeringPlacement(canonical?.offering);
      const cloud = placed
        ? placed === "cloud"
        : Boolean(
            deployment?.server_mode === "cloud" ||
              deployment?.provider_id ||
              deployment?.lease_provider,
          );
      const unmanaged = unmanagedCardsOn(server.id);
      const outside = new Set(unmanaged.map((card) => card.runtime.id));
      return {
        server,
        axes: canonical ? canonicalServerAxes(canonical) : undefined,
        href: serverDetailHref({
          serverId: canonical?.id ?? server.id,
          deploymentId: server.kit_deployment_id,
        }),
        facts: [
          cloud ? tr("ui.services.cloudVps") : tr("ui.services.localNode"),
        ],
        addUseCasesHref: placeUseCasesHref(canonical?.id ?? server.id),
        capacity: getServerCapacity(server),
        cards: applicationsOnBoard(
          registry.services.filter((service) => {
            const runtime = canonicalById.get(service.id ?? "");
            return (
              service.server_id === server.id &&
              service.kit_deployment_id === server.kit_deployment_id &&
              !(service.id && outside.has(service.id)) &&
              !(runtime && isHostUnit(runtime))
            );
          }),
        ).map(placementCardFor),
        unmanaged,
      };
    }),
  );

  /** Adding a server: to the one StackKit there is, else through creation. */
  const boardAddServerHref = $derived(
    addServerHref(
      registry.kit_deployments.length === 1
        ? registry.kit_deployments[0]?.id
        : undefined,
    ),
  );

  /**
   * What the owner can do with the open row: the entries its "…" menu on the
   * board lists, so the sheet and the menu never offer different things.
   */
  const detailActions = $derived.by((): EntityAction[] => {
    if (!detailServiceId) return [];
    const parts = applicationOf(detailServiceId)?.components ?? [];
    const onCard = new Set([detailServiceId, ...parts.map((part) => part.id)]);
    for (const column of placementColumns) {
      const menu =
        column.cards.find((card) => onCard.has(card.service.id ?? ""))?.menu ??
        column.unmanaged.find((card) => card.runtime.id === detailServiceId)
          ?.menu;
      if (menu) return menu.filter((action) => action.id !== "details");
    }
    return [];
  });

  /** The one action list of the opened application. */
  const detailAppActions = $derived.by((): AppAction[] => {
    if (detailMembers.length > 0) {
      return appActionsFor(detailMembers, detailRegistryService);
    }
    // A registry row without a live report: the board menu's entries.
    return detailActions.flatMap((entry): AppAction[] =>
      entry.icon
        ? [
            {
              id: entry.id as AppAction["id"],
              label: entry.label,
              icon: entry.icon as unknown as AppAction["icon"],
              state: entry.state === "disabled" ? "disabled" : "ready",
              disabledReason: entry.disabledReason,
              href: entry.href,
              onSelect: entry.onSelect,
              destructive: entry.destructive,
            },
          ]
        : [],
    );
  });

  /** "Part of your homelab": yes for a managed row, not yet for a found one. */
  function homelabMembership(state?: string): string {
    if (state === "managed") return tr("ui.serviceSheet.fact.homelabYes");
    if (state === "observed") return tr("ui.serviceSheet.fact.homelabNo");
    return tr("ui.common.unknown");
  }

  const featureFlags = features.allFeatures;
  /** Default off. A missing flag definition keeps today's server columns. */
  const placementClassesOn = $derived(
    $featureFlags.get(PLACEMENT_BOARD_CLASSES_FLAG)?.enabled ??
      getDefaultEnabled(PLACEMENT_BOARD_CLASSES_FLAG),
  );
  // With the Guard terminal shown, the sheet offers Open only when the
  // service's terminal opens, and otherwise says why.
  const terminalFactsOn = $derived(terminalFactsShown($featureFlags));

  function placementClassInput(runtime: CanonicalService) {
    return {
      id: runtime.id,
      name: runtime.application_display_name || runtime.name,
      applicationKey: runtime.application_key,
      serviceKey: runtime.service_key,
      catalogId: runtime.catalog?.id,
      targetKind: runtime.target_kind,
      placementClass: runtime.placement_class,
      serverId: runtime.server_id,
      providerId: runtime.placement?.provider_id,
    };
  }

  const placementClassView = $derived.by(() => {
    if (!placementClassesOn) return null;
    const partition = partitionPlacementBoard({
      applications: serviceApplications.map((application) => ({
        id: application.application_id,
        name: application.display_name,
        applicationKey: application.application_key,
        catalogId: application.catalog?.id,
        serverId: application.server_id,
        system: application.system,
        components: application.components.map(placementClassInput),
      })),
      services: canonicalServices.map(placementClassInput),
    });
    const lifted = new Set(partition.liftedIds);
    const cardFor = (
      item: (typeof partition.native)[number],
      native: boolean,
    ) => {
      const row = item.serviceId
        ? runtimeServiceRows.find(
            (candidate) => candidate.id === item.serviceId,
          )
        : undefined;
      const status = row?.status ?? "unknown";
      return {
        key: `${item.kind}:${item.id}`,
        name: item.name || row?.name || item.id,
        meta: native
          ? tr("ui.placementClasses.native.meta")
          : item.providerId
            ? tr("ui.placementClasses.managed.provider", {
                provider: item.providerId,
              })
            : tr("ui.placementClasses.managed.meta"),
        serviceId: item.serviceId,
        status,
        statusLabel: row?.statusLabel,
        native,
        managedServiceSlots: item.managedServiceSlots,
      };
    };
    return {
      native: partition.native.map((item) => cardFor(item, true)),
      managed: partition.managed.map((item) => cardFor(item, false)),
      columns: columnsWithoutLifted(placementColumns, lifted),
    };
  });

  /** A running unwind is labelled as such, not as a move (display row 2). */
  function boardStatusLabel(service: RegistryService): string | undefined {
    return moveStatusFor(service)?.row === 2
      ? tr("applicationMove.status.unwindingBadge")
      : undefined;
  }

  /** The card's move presentation and its "Start it here again" offer. */
  function boardMoveStatus(service: RegistryService) {
    const shown = moveStatusFor(service);
    if (!shown) return undefined;
    const jobId = service.move_status?.job_id ?? "";
    const failure = unwindFailures[jobId];
    return {
      tone: shown.tone,
      unwind: shown.unwind,
      submitting: Boolean(unwindSubmitting[jobId]),
      failure: failure ? tr(failure) : "",
      onunwind: () => void startUnwind(service),
    };
  }

  /** Containers of one server that are not part of the homelab yet. */
  function unmanagedCardsOn(serverId: string): UnmanagedCard[] {
    const ids = new Set(
      unmanagedOn(canonicalServices, serverId).map((service) => service.id),
    );
    return runtimeServiceRows
      .filter((row) => ids.has(row.runtime.id))
      .map((row) => {
        const runtime = row.runtime;
        const stacked = runtime.adoption?.stack_it?.state === "stacked";
        const canStack = runtime.allowed_actions.includes("adopt");
        const stackRefusal = canStack
          ? undefined
          : (adoptionDeniedReason(runtime) ??
            adoptionUnavailableReason(runtime.adoption));
        const showDetails = () => openServiceSheet(runtime.id);
        return {
          key: runtime.id,
          runtime,
          name: row.name,
          logoUrl: row.logoSrc,
          openHref: row.accessUrl,
          status: row.status,
          canStack,
          stacked,
          menu: [
            // Offered when the server admits it, listed with its reason when
            // it names one; never offered as a live action it would refuse.
            ...(stacked || (!canStack && !stackRefusal)
              ? []
              : [
                  rowAction("adopt", tr("ui.services.stackIt"), Layers, {
                    reason: stackRefusal,
                    onSelect: () => openAdoptionDialog(runtime, false),
                  }),
                ]),
            rowAction("details", tr("entity.app.details"), Info, {
              onSelect: showDetails,
            }),
          ],
          onDetails: showDetails,
        };
      });
  }

  function cancelMigration() {
    if (moveSubmitting) return;
    moveSource = null;
    moveTarget = null;
    moveFailure = null;
  }

  /**
   * The owner's confirmation in the dialog is the approval the relocation API
   * requires. A retry of the same move reuses its Idempotency-Key, so a lost
   * acceptance never starts a second transfer.
   */
  async function confirmMigration(target: RegistryServer) {
    const service = moveSource;
    const move = service?.move;
    const destination = move?.destinations.find(
      (candidate) =>
        candidate.server_id === target.id &&
        candidate.kit_deployment_id === target.kit_deployment_id,
    );
    if (!service || !move || !destination || moveSubmitting) return;
    const stackId = service.kit_deployment_id;
    const useCase = move.use_case?.trim() || "";
    const request: ApplicationMoveRequest = useCase
      ? {
          engine: "native",
          source_agent_id: move.source_agent_id,
          destination_stack_id: destination.kit_deployment_id,
          destination_agent_id: destination.agent_id,
          use_case: useCase,
        }
      : {
          engine: "native",
          source_agent_id: move.source_agent_id,
          destination_stack_id: destination.kit_deployment_id,
          destination_agent_id: destination.agent_id,
          workloads: [move.workload_ref],
        };
    const keyScope = useCase
      ? `move:${stackId}:use_case:${useCase}`
      : `move:${stackId}:workload:${move.workload_ref}`;
    const idempotencyKey = mintExtendWizardIdempotencyKey(
      keyScope,
      JSON.stringify(request),
    );
    moveSubmitting = true;
    moveFailure = null;
    try {
      const accepted = await startApplicationMove({
        sourceStackId: stackId,
        request,
        idempotencyKey,
      });
      clearExtendWizardIdempotencyKey(keyScope);
      const memberWorkloadSet = new Set(move.use_case_workloads ?? []);
      const serviceIds = registry.services
        .filter(
          (candidate) =>
            candidate.kit_deployment_id === stackId &&
            candidate.server_id === service.server_id &&
            (useCase
              ? candidate.move?.use_case === useCase ||
                (candidate.move?.workload_ref !== undefined &&
                  memberWorkloadSet.has(candidate.move.workload_ref))
              : candidate.move?.workload_ref === move.workload_ref),
        )
        .map((candidate) => candidate.id)
        .filter((id): id is string => Boolean(id));
      const boardKey = useCase
        ? `${stackId}\nuse_case:${useCase}`
        : `${stackId}\n${move.workload_ref}`;
      boardMoves = {
        ...Object.fromEntries(
          Object.entries(boardMoves).filter(
            ([, other]) => !other.serviceIds.some((id) => serviceIds.includes(id)),
          ),
        ),
        [boardKey]: {
          stackId,
          jobId: accepted.job_id,
          serviceIds,
          statusUnavailable: false,
        },
      };
      moveSource = null;
      moveTarget = null;
      void pollBoardMoves();
    } catch (cause) {
      const parsed = parseApiError(cause);
      moveFailure = parsed.message;
      moveFailureKey = applicationMoveRefusalKey(parsed.details);
    } finally {
      moveSubmitting = false;
    }
  }

  function isServiceMigrating(serviceId: string | undefined): boolean {
    if (!serviceId) return false;
    const service = registry.services.find((s) => s.id === serviceId);
    const shown = moveStatusFor(service);
    if (shown) return shown.tone === "active";
    return hasTrackedMigration(serviceId) || hasPersistedMigration(service);
  }

  function hasActiveMigrations(): boolean {
    return (
      Object.values(boardMoves).some((move) => !moveJobTerminal(move.job)) ||
      registry.services.some(
        (service) =>
          hasPersistedMigration(service) ||
          (service.move_status !== undefined &&
            moveStatusActive(service.move_status)),
      )
    );
  }

  /** The display row of the application's shown move, if it has one. */
  function moveStatusFor(
    service: RegistryService | undefined,
  ): MoveStatusDisplay | undefined {
    return service?.move_status
      ? moveStatusDisplay(service.move_status)
      : undefined;
  }

  /**
   * The accepted unwind shows at once, as the registry will report it: its
   * job pending and no further offer. It keeps the board polling, and the
   * next read that succeeds replaces it with the server's state.
   */
  function markUnwinding(jobId: string, unwindJobId: string) {
    registryChanges += 1;
    registry = {
      ...registry,
      services: registry.services.map((candidate) =>
        candidate.move_status?.job_id === jobId
          ? {
              ...candidate,
              move_status: {
                ...candidate.move_status,
                unwind_job_id: unwindJobId,
                unwind_job_state: "pending",
                can_unwind: false,
              },
            }
          : candidate,
      ),
    };
  }

  /**
   * "Start it here again": claims one unwind attempt of the interrupted move.
   * A 409 means the state changed; the registry read that follows shows it.
   */
  async function startUnwind(service: RegistryService) {
    const status = service.move_status;
    if (!status?.can_unwind || unwindSubmitting[status.job_id]) return;
    unwindSubmitting = { ...unwindSubmitting, [status.job_id]: true };
    let failure: MessageKey | null = null;
    try {
      const accepted = await startApplicationUnwind({
        sourceStackId: service.kit_deployment_id,
        jobId: status.job_id,
      });
      markUnwinding(status.job_id, accepted.unwind_job_id);
    } catch (cause) {
      const parsed = parseApiError(cause);
      failure = applicationUnwindFailureKey(parsed.status, parsed.details);
    }
    await refreshRegistryQuietly();
    unwindSubmitting = { ...unwindSubmitting, [status.job_id]: false };
    if (failure) {
      unwindFailures = { ...unwindFailures, [status.job_id]: failure };
    }
  }

  function moveJobTerminal(job: JobDetail | undefined): boolean {
    return [
      "completed",
      "success",
      "failed",
      "error",
      "canceled",
      "cancelled",
    ].includes(job?.state ?? "");
  }

  async function pollBoardMoves() {
    // Only the polled keys are written back: a move accepted while this poll
    // awaits is kept as boardMoves holds it then.
    const next: Record<string, BoardMove> = {};
    let finished = false;
    for (const [key, move] of Object.entries(boardMoves)) {
      if (!servicesPageActive) return;
      if (moveJobTerminal(move.job)) continue;
      try {
        const job = await getJob(move.jobId);
        // The move job belongs to the source StackKit.
        const foreign = Boolean(
          job.kit_deployment_id && job.kit_deployment_id !== move.stackId,
        );
        next[key] = foreign
          ? { ...move, statusUnavailable: true }
          : { ...move, job, statusUnavailable: false };
        finished ||= !foreign && moveJobTerminal(job);
      } catch {
        next[key] = { ...move, statusUnavailable: true };
      }
    }
    if (!servicesPageActive) return;
    // Written back only where the same move is still held: an entry forgotten
    // or replaced while this poll awaited stays so.
    const merged = { ...boardMoves };
    let changed = false;
    for (const [key, polled] of Object.entries(next)) {
      if (merged[key]?.jobId !== polled.jobId) continue;
      merged[key] = { ...polled, serviceIds: merged[key].serviceIds };
      changed = true;
    }
    if (changed) boardMoves = merged;
    if (finished) void refreshRegistryQuietly();
  }

  function getMigrationMessage(serviceId: string | undefined): string {
    if (!serviceId) return "";
    const shown = moveStatusFor(
      registry.services.find((service) => service.id === serviceId),
    );
    if (shown) return tr(shown.key);
    const move = boardMoveFor(serviceId);
    if (move && moveJobTerminal(move.job)) {
      const outcome = applicationMoveOutcome(move.job);
      return tr(`applicationMove.outcome.${outcome?.state ?? "failed"}`);
    }
    if (move?.statusUnavailable) return tr("applicationMove.statusUnavailable");
    if (move || isServiceMigrating(serviceId)) {
      return tr("applicationMove.running");
    }
    return "";
  }

  async function handleRemoveOld(serviceId: string) {
    if (
      !(await confirmInApp({
        title: tr("ui.services.deleteArchivedService"),
        message: tr("ui.services.thisPermanentlyDeletesTheArchived"),
        confirmText: tr("ui.settings.delete"),
        tone: "danger",
      }))
    ) {
      return;
    }
    try {
      saving = true;
      actionError = null;
      await deleteRegistryService(serviceId);
      registryChanges += 1;
      registry = {
        ...registry,
        services: registry.services.filter((s) => s.id !== serviceId),
      };
    } catch (err) {
      actionError =
        err instanceof Error
          ? err.message
          : tr("ui.services.failedToDeleteArchivedService");
    } finally {
      saving = false;
    }
  }
</script>

{#if stackIt}{#key `${stackIt.service.id}:${stackIt.mode}`}<StackItDialog
      service={stackIt.service}
      mode={stackIt.mode}
      onClose={closeStackIt}
      onComplete={refreshRegistryQuietly}
    />{/key}{/if}

{#if containerTerminal}
  <LazyView
    quiet
    load={loadTerminalModal}
    props={{
      serverId: containerTerminal.serverId,
      serverName: containerTerminal.serverName,
      container: containerTerminal.container,
      onClose: () => (containerTerminal = null),
    }}
    onAbort={() => (containerTerminal = null)}
  />
{/if}

{#if adoptionService}{#key `${adoptionService.id}:${releaseAdoption}`}<ServiceAdoptionDialog
      service={adoptionService}
      release={releaseAdoption}
      onClose={closeAdoptionDialog}
      onComplete={refreshRegistryQuietly}
    />{/key}{/if}

<div
  class="p-4 md:p-6 animate-in fade-in duration-300"
  data-testid="services-page"
>
  <!-- One view-switcher pattern across the app: a group of toggle buttons,
       like the server list and Apps. It selects which content the page
       shows, so it stays visible at every width. -->
  {#snippet modeSwitch()}
    <div data-testid="services-mode-switch">
      <SegmentedControl
        items={[
          { value: "services", label: tr("nav.allServices") },
          { value: "servers", label: tr("nav.servicesPlacement") },
          { value: "use-cases", label: tr("ui.homelab.installedUseCases") },
        ]}
        value={activeTab}
        label={tr("ui.services.servicesMode")}
        onchange={setActiveTab}
      />
    </div>
  {/snippet}

  <!-- The page's one primary action: the creation wizard adding use cases. -->
  {#snippet addUseCases(testId: string)}
    <span class="contents" data-testid={testId}>
      <LinkButton href={placeUseCasesHref()} variant="primary">
        <Plus class="h-4 w-4" aria-hidden="true" />
        {tr("ui.services.addUseCases")}
      </LinkButton>
    </span>
  {/snippet}

  {#if wide.current}
    <PageHeader title={tr("ui.services.services")}>
      {#snippet actions()}
        <div class="flex flex-wrap items-center gap-3">
          {@render modeSwitch()}
          {@render addUseCases("services-add-use-cases")}
        </div>
      {/snippet}
    </PageHeader>
  {:else}
    <!-- Phone head: the title with the primary action, then the switch as
         one row that never wraps (it scrolls sideways if a language is long). -->
    <PageHeader title={tr("ui.services.services")}>
      {#snippet actions()}
        {@render addUseCases("services-add-use-cases")}
      {/snippet}
    </PageHeader>
    <div class="-mx-1 -mt-1 mb-3 overflow-x-auto whitespace-nowrap p-1">
      {@render modeSwitch()}
    </div>
  {/if}

  {#if actionError}
    <ErrorCallout
      class="mb-4"
      testId="services-action-error"
      message={actionError}
    />
  {/if}

  {#if activeTab === "services"}
    <!-- Applications View -->
    {#if inventoryLoading}
      <LoadingNote
        class="mb-6"
        label={tr("ui.services.loadingCanonicalServiceInventory")}
        testid="inventory-services-loading"
      />
    {:else if inventoryError}
      <ErrorCallout
        class="mb-6"
        testId="inventory-services-error-panel"
        message={inventoryError}
      />
    {/if}

    {#if inventoryRejected.length > 0}
      <section
        class="mb-6 flex gap-3 rounded-lg border border-warning/30 bg-warning/10 p-4 text-sm text-warning"
        role="status"
        data-testid="inventory-rows-rejected"
      >
        <AlertTriangle class="mt-0.5 h-5 w-5 shrink-0" />
        <div class="min-w-0">
          <p class="font-semibold">
            {trn("ui.serviceCards.rowsRejected", inventoryRejected.length)}
          </p>
          <p class="mt-1 text-warning/80">
            {tr("ui.serviceCards.rowsRejectedHint")}
          </p>
        </div>
      </section>
    {/if}

    {#if !loading && !registryError && applicationSummary().total > 0}
      {@const s = applicationSummary()}
      <div
        class="-mx-1 mb-4 overflow-x-auto whitespace-nowrap p-1 animate-in fade-in duration-200"
        data-testid="services-status-filter"
      >
        <SegmentedControl
          items={[
            { value: "all", label: `${tr("ui.services.all")} ${s.total}` },
            { value: "running", label: `${tr("ui.services.running")} ${s.running}` },
            { value: "pending", label: `${tr("ui.services.pending")} ${s.pending}` },
            { value: "observed", label: `${tr("ui.services.filterNotInHomelab")} ${s.observed}` },
            { value: "error", label: `${tr("ui.services.error")} ${s.error}` },
          ]}
          value={statusFilter}
          label={tr("ui.services.applications")}
          onchange={(next) => (statusFilter = next)}
        />
      </div>
    {/if}

    {#if !inventoryLoading && !inventoryError}
      <ServiceList
        groups={applicationGroups}
        title={tr("ui.services.applications")}
        countLabel={trn(
          "ui.services.applicationsShown",
          applicationSummary().total,
          {
            shown: applicationRows.length,
          },
        )}
        emptyTitle={serviceApplications.length === 0
          ? tr("ui.services.noApplicationsReported")
          : tr("ui.services.noApplicationsMatching", { status: statusFilter })}
        emptyBody={serviceApplications.length === 0
          ? tr("ui.services.noApplicationsBody")
          : tr("ui.services.clearTheFilterToShow")}
        emptyAction={serviceApplications.length === 0
          ? emptyAddUseCases
          : undefined}
        testId="runtime-service-list"
        cardTestId="runtime-service-card"
      >
        {#snippet children(item)}
          {@const application = applicationById.get(item.id)}
          {#if application}
            <!-- Actions live on the card's capability row; governed operations
                 (verify, move, adopt, delete) live in the detail sheet. The
                 inline strip keeps the result of the last action visible. -->
            {#each applicationActionLines(application, tracker, actionError) as line (line.componentId)}
              {@const serviceActionJob = line.job}
              <div
                class="mt-1 rounded border border-border/70 bg-muted/25 p-2 text-xs"
                data-testid="managed-service-action-status"
                data-service-id={line.componentId}
                role={actionFailed(serviceActionJob) ? "alert" : "status"}
              >
                <p class="font-medium text-foreground">
                  {tr("ui.serviceCards.jobLine", {
                    name: line.name,
                    action: actionLabel(serviceActionJob.action),
                    state: label(actionState(serviceActionJob)),
                  })}
                  {#if serviceActionJob.converging}{tr(
                      "ui.services.verifying",
                    )}{/if}
                </p>
                {#if serviceActionJob.detail}<p
                    class="mt-1 text-muted-foreground"
                  >
                    {serviceActionJob.detail}
                  </p>{/if}
              </div>
            {/each}
          {/if}
        {/snippet}
      </ServiceList>

      {#snippet emptyAddUseCases()}
        {@render addUseCases("services-empty-add-use-cases")}
      {/snippet}

      {#if systemServices.containers.length > 0}
        <div class="mt-10">
          <ServiceList
            groups={systemServices.containers}
            title={tr("ui.services.systemServices")}
            countLabel={tr(
              "ui.services.observedTechnicalComponentsWithoutApplication",
            )}
            emptyTitle={tr("ui.services.noSystemServices")}
            emptyBody={tr(
              "ui.services.unclassifiedRuntimeComponentsAppearHere",
            )}
            display="adaptive"
            testId="system-service-list"
            cardTestId="system-service-card"
          />
        </div>
      {/if}

      {#if systemServices.hostUnitCount > 0}
        <details
          class="group mt-10 rounded-xl border border-border/60 bg-card"
          data-testid="host-units"
        >
          <summary
            class="flex cursor-pointer list-none items-center justify-between gap-3 px-4 py-3 text-sm"
          >
            <span class="shrink-0 font-medium text-foreground">
              {tr("ui.services.hostUnits", {
                count: systemServices.hostUnitCount,
              })}
            </span>
            <span class="flex min-w-0 items-center gap-3">
              {#if systemServices.hostUnitsFailing > 0}
                <span
                  class="flex items-center gap-1.5 text-destructive"
                  data-testid="host-units-failing"
                >
                  <AlertTriangle class="size-4 shrink-0" aria-hidden="true" />
                  {trn(
                    "ui.services.hostUnitsFailing",
                    systemServices.hostUnitsFailing,
                  )}
                </span>
              {/if}
              <ChevronDown
                class="size-4 shrink-0 text-muted-foreground transition-transform group-open:rotate-180"
                aria-hidden="true"
              />
            </span>
          </summary>
          <div class="border-t border-border/50 p-4">
            <ServiceList
              groups={systemServices.hostUnits}
              heading={false}
              title={tr("ui.services.hostUnits", {
                count: systemServices.hostUnitCount,
              })}
              emptyTitle=""
              emptyBody=""
              display="adaptive"
              testId="host-unit-list"
              cardTestId="system-service-card"
            />
          </div>
        </details>
      {/if}

    {/if}

    {#if registryError}
      <div
        class="flex gap-3 rounded-lg border border-warning/30 bg-warning/10 p-4 text-sm text-warning animate-in fade-in"
        role="status"
        data-testid="registry-services-warning"
      >
        <AlertTriangle class="mt-0.5 h-5 w-5 shrink-0 text-warning" />
        <div class="min-w-0">
          <p class="font-semibold">
            {tr("ui.services.applicationManagementIsTemporarilyUnavailable")}
          </p>
          <p class="mt-1 text-warning/80">
            {tr("ui.services.anyRuntimeInventoryShownAbove")}
          </p>
          <p class="mt-2 break-words font-mono text-xs text-warning/70">
            {registryError}
          </p>
          <Button
            variant="secondary"
            size="sm"
            class="mt-3"
            onclick={() => void loadRegistryManagement()}
          >
            {tr("ui.services.retryManagementData")}
          </Button>
        </div>
      </div>
    {/if}
  {:else if activeTab === "use-cases"}
    <InstalledUseCases />
  {:else if placementClassView}
    <PlacementClassBoard
      native={placementClassView.native}
      managed={placementClassView.managed}
      columns={placementClassView.columns}
      {loading}
      {registryError}
      {cockpitStale}
      {cockpitError}
      addServerHref={boardAddServerHref}
      onretry={() => void loadRegistryManagement()}
      onopen={(serviceId) => openServiceSheet(serviceId)}
      onmove={openMigration}
      onstack={(card) => openAdoptionDialog(card.runtime, false)}
    />
  {:else}
    <PlacementBoard
      columns={placementColumns}
      {loading}
      {registryError}
      {cockpitStale}
      {cockpitError}
      addServerHref={boardAddServerHref}
      onretry={() => void loadRegistryManagement()}
      onmove={openMigration}
      onstack={(card) => openAdoptionDialog(card.runtime, false)}
    />
  {/if}
</div>

{#if moveSource && moveTarget}
  <ServiceMoveDialog
    applicationName={applicationLabel(moveSource)}
    useCase={moveSource.move?.use_case}
    memberApplications={moveSource.move?.use_case_service_names ??
      moveSource.move?.use_case_workloads ??
      []}
    sourceNodeName={moveSource.server_name ?? ""}
    targets={moveTargetsFor(moveSource).map((server) => ({
      server,
      label: moveTargetLabel(server),
    }))}
    initialTargetKey={placementServerKey(moveTarget)}
    warnings={moveSource.move?.warnings ?? []}
    blockedTargets={blockedMoveTargetsAmong(registry.servers, moveSource).map(
      ({ server, entry }) => ({
        server,
        label: moveTargetLabel(server),
        code: entry.code,
      }),
    )}
    submitting={moveSubmitting}
    failure={moveFailure}
    failureKey={moveFailureKey}
    oncancel={cancelMigration}
    onconfirm={confirmMigration}
  />
{/if}


{#snippet sheetExtras()}
  {#if detailRuntimeService && detailStackIt?.state === "stacked"}
    <div class="py-2.5 text-sm" data-testid="stacked-original">
      <p class="text-muted-foreground">
        {detailStackIt.retain_until
          ? tr("ui.services.originalKeptUntil", {
              date: formatDate(detailStackIt.retain_until),
            })
          : tr("ui.services.originalKept")}
      </p>
      <div class="mt-2 flex flex-wrap gap-2">
        <Button
          variant="secondary"
          size="sm"
          disabled={!detailStackIt.restore_available}
          onclick={() =>
            openStackedOriginal(detailRuntimeService, "restore_original")}
          testId="restore-original">{tr("ui.services.restoreOriginal")}</Button
        >
        <Button
          variant="destructive"
          size="sm"
          disabled={!detailStackIt.release_original_available}
          onclick={() =>
            openStackedOriginal(detailRuntimeService, "release_original")}
          testId="remove-original">{tr("ui.services.removeOriginal")}</Button
        >
      </div>
    </div>
  {/if}
  {#if detailRegistryService?.status === "archived"}
    <div class="py-2.5">
      <Button
        variant="destructive"
        size="sm"
        onclick={() => handleRemoveOld(detailRegistryService.id!)}
        disabled={saving}
      >
        <Trash2 class="h-3.5 w-3.5" />
        {tr("ui.services.removeOldCopy")}
      </Button>
    </div>
  {/if}
{/snippet}

{#if detailOpen}
  <ApplicationDetailSheet
    open={detailOpen}
    onclose={closeServiceSheet}
    service={detailRuntimeService}
    members={detailMembers}
    nodeName={detailRow?.targetLabel || detailRow?.runtimeTargetName || detailRegistryService?.server_name}
    {tracker}
    actions={detailAppActions}
    status={detailRow?.status ||
      (detailRegistryService ? serviceCardStatus(detailRegistryService) : undefined)}
    statusLabel={detailRow?.statusLabel}
    operationLabel={detailRow?.workflowLabel}
    applicationHref={detailApplication
      ? `/services/${encodeURIComponent(detailApplication.application_id)}`
      : undefined}
    applicationLabel={detailApplication
      ? `${detailApplication.display_name} · ${trn("ui.services.componentCount", detailApplication.components.length)}`
      : undefined}
    fallback={!detailRuntimeService && detailRegistryService
      ? {
          name: applicationLabel(detailRegistryService),
          facts: [
            {
              label: tr("ui.serviceSheet.fact.status"),
              value: stateLabel(detailRegistryService.status),
            },
            ...(detailRegistryService.server_name
              ? [
                  {
                    label: tr("ui.serviceSheet.fact.server"),
                    value: detailRegistryService.server_name,
                  },
                ]
              : []),
            {
              label: tr("ui.serviceSheet.fact.homelab"),
              value: homelabMembership(detailRegistryService.management_state),
            },
          ],
        }
      : undefined}
    operationsExtra={sheetExtras}
    bind:tab={detailTab}
  />
{/if}
