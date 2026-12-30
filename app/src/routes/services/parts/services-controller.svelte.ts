import { page } from "$app/state";
import type {
  CanonicalServer,
  RegistryServer,
  RegistryService,
  ServiceRegistryPayload,
} from "#lib/api/registry.js";
import type {
  CanonicalService,
  ServiceApplication,
  ServiceRowRejection,
} from "#lib/api/services.js";
import type { MessageKey } from "#lib/i18n.svelte.js";
import type { CockpitRefreshState } from "#lib/monitoring/cockpit-snapshot.js";
import type { GovernedServiceAction } from "#lib/service-card-adapter.js";
import type {
  AppAction,
  ApplicationAction,
} from "#lib/services/application-actions.js";
import { applicationReading } from "#lib/services/application-reading.js";
import type { PlacementColumn } from "#lib/services/placement.js";
import { ServiceActionTracker } from "#lib/services/service-action-tracker.svelte.js";
import type { InstalledUseCasesByStack } from "#lib/services/use-case-owner.js";
import type { EntityAction } from "@kombiverselabs/ui/entity";
import type {
  ServiceCardAction,
  ServiceDetailTab,
} from "@kombiverselabs/ui/service";
import * as derived from "./controller/derived.js";
import {
  createServicesControllerBookkeeping,
  type ServicesControllerOptions,
} from "./controller/host.js";
import * as interactions from "./controller/interactions.js";
import * as lifecycle from "./controller/lifecycle.js";
import {
  loadRegistryManagement as runLoadRegistryManagement,
  refreshRegistryQuietly as runRefreshRegistryQuietly,
} from "./controller/loaders.js";
import * as moves from "./controller/moves.js";
import type {
  PlacementActionCallbacks,
  PlacementActionContext,
} from "./placement-projections.js";
import {
  emptyRegistry,
  servicesTabFrom,
  type BoardMove,
  type ContainerTerminalState,
  type RuntimeServiceRow,
  type ServerAccessEntry,
  type ServicesTab,
  type StackItModalState,
} from "./types.js";

export type { ServicesControllerOptions };

export class ServicesController {
  private readonly options: ServicesControllerOptions;
  private readonly bookkeeping = createServicesControllerBookkeeping();

  registry = $state<ServiceRegistryPayload>(emptyRegistry);
  canonicalServices = $state<CanonicalService[]>([]);
  /** The server registry; only adds status and links to the board's columns. */
  canonicalServers = $state<CanonicalServer[]>([]);
  serviceApplications = $state<ServiceApplication[]>([]);
  loading = $state(true);
  inventoryLoading = $state(true);
  saving = $state(false);
  registryError = $state<string | null>(null);
  inventoryError = $state<string | null>(null);
  actionError = $state<string | null>(null);
  /** Rows the client could not read; the rest of the list still renders. */
  inventoryRejected = $state<ServiceRowRejection[]>([]);
  /** Installed use cases per StackKit, for "Remove"; null until read. */
  installedUseCases = $state<InstalledUseCasesByStack | null>(null);
  statusFilter = $state<string>("all");
  adoptionService = $state<CanonicalService | null>(null);
  releaseAdoption = $state(false);
  /** "Stack it" of an unmanaged container, or an action on its kept original. */
  stackIt = $state<StackItModalState | null>(null);
  selectedKitDeploymentId = $state("");
  selectedServerId = $state("");

  // A navigation (the Services flyout, a back link) selects its view; the
  // switch below overrides it and updates the address without a navigation.
  activeTab = $derived<ServicesTab>(
    servicesTabFrom(page.url.searchParams.get("tab")),
  );

  // Service detail sheet — driven by ?service={id} shallow routing so it
  // deep-links, the back button closes it, and board state survives.
  detailTab = $state<ServiceDetailTab>("overview");
  /**
   * The sheet's own state, kept in step with the URL rather than derived from
   * it: `page.url` does not follow a shallow `pushState` in this SvelteKit
   * version, so a derivation off it renders a deep link correctly and then
   * never reacts to a click. Open/close set this directly and popstate re-reads
   * the address bar, so deep link, click and back all agree.
   */
  detailServiceId = $state<string | null>(null);

  /** The open container terminal: one managed service container on its server. */
  containerTerminal = $state<ContainerTerminalState | null>(null);
  serverAccessById = $state<Record<string, ServerAccessEntry>>({});

  boardMoves = $state<Record<string, BoardMove>>({});
  moveSource = $state<RegistryService | null>(null);
  moveTarget = $state<RegistryServer | null>(null);
  moveSubmitting = $state(false);
  moveFailure = $state<string | null>(null);
  moveFailureKey = $state<MessageKey>("applicationMove.failed");
  // "Start it here again" per move job: a request in flight, and the line a
  // failed request leaves on the card until the next registry read.
  unwindSubmitting = $state<Record<string, boolean>>({});
  unwindFailures = $state<Record<string, MessageKey>>({});
  cockpitState = $state<CockpitRefreshState>({
    snapshot: null,
    stackId: "",
    stale: false,
    error: null,
    generation: 0,
  });

  readonly tracker = new ServiceActionTracker({
    refresh: () => this.refreshRegistryQuietly(),
    reading: (serviceId) =>
      applicationReading(this.canonicalServices, serviceId),
  });

  private readonly placementCallbacks: PlacementActionCallbacks =
    interactions.createPlacementCallbacks(this);

  constructor(options: ServicesControllerOptions) {
    this.options = options;
  }

  cockpitStale = $derived(this.cockpitState.stale);
  cockpitError = $derived(this.cockpitState.error);
  activeCockpit = $derived(derived.activeCockpitValue(this));
  placementContext = $derived({
    servers: this.registry.servers,
    kitDeployments: this.registry.kit_deployments,
  });
  runtimeServiceRows = $derived.by<RuntimeServiceRow[]>(() =>
    derived.runtimeServiceRowsValue(this),
  );
  canonicalById = $derived(derived.canonicalByIdValue(this));
  detailRow = $derived(derived.detailRowValue(this));
  detailApplication = $derived(derived.detailApplicationValue(this));
  /** Every component of the opened application. */
  detailMembers = $derived<CanonicalService[]>(
    derived.detailMembersValue(this),
  );
  /** Board rows may reference registry services without a canonical row yet. */
  detailRegistryService = $derived(derived.detailRegistryServiceValue(this));
  /** The canonical runtime row, which is where the owner guardrail lives. */
  detailRuntimeService = $derived(this.detailRow?.runtime);
  detailTerminal = $derived(derived.detailTerminalValue(this));
  detailOpen = $derived(
    Boolean(
      this.detailServiceId && (this.detailRow || this.detailRegistryService),
    ),
  );
  filteredRuntimeServiceRows = $derived(
    derived.filteredRuntimeServiceRowsValue(this),
  );
  runtimeServiceGroups = $derived(derived.runtimeServiceGroupsValue(this));
  applicationRows = $derived.by(() => derived.applicationRowsValue(this));
  applicationById = $derived(derived.applicationByIdValue(this));
  applicationGroups = $derived(derived.applicationGroupsValue(this));
  systemServices = $derived(derived.systemServicesValue(this));
  applicationSummary = $derived(derived.applicationSummaryValue(this));

  private actionContext = $derived.by<PlacementActionContext>(() =>
    derived.buildActionContext(
      this,
      this.options.getTerminalFactsOn(),
      this.placementCallbacks,
    ),
  );

  placementColumns = $derived.by((): PlacementColumn[] =>
    derived.placementColumnsValue(this, this.actionContext),
  );
  /** Adding a server: to the one StackKit there is, else through creation. */
  boardAddServerHref = $derived(derived.boardAddServerHrefValue(this));
  detailActions = $derived.by((): EntityAction[] =>
    derived.detailActionsValue(this),
  );
  detailAppActions = $derived.by((): AppAction[] =>
    derived.detailAppActionsValue(this, this.actionContext),
  );
  placementClassView = $derived.by(() =>
    derived.placementClassViewValue(this, this.options.getPlacementClassesOn()),
  );

  setActiveTab = (next: string) => interactions.setActiveTabAction(this, next);
  ensureServerAccess = (serverId: string) =>
    interactions.ensureServerAccessAction(this, this.bookkeeping, serverId);
  openContainerTerminal = async (
    runtime: CanonicalService,
    serverName: string,
  ) =>
    interactions.openContainerTerminalAction(
      this,
      this.bookkeeping,
      this.options.getTerminalFactsOn,
      runtime,
      serverName,
    );
  closeContainerTerminal = () =>
    interactions.closeContainerTerminalAction(this);
  syncServiceSheetFromLocation = () =>
    interactions.syncServiceSheetFromLocationAction(this);
  openServiceSheet = (serviceId: string, tab: ServiceDetailTab = "overview") =>
    interactions.openServiceSheetAction(this, serviceId, tab);
  closeServiceSheet = () => interactions.closeServiceSheetAction(this);
  openAdoptionDialog = (service: CanonicalService, release: boolean) =>
    interactions.openAdoptionDialogAction(this, service, release);
  openStackedOriginal = (
    service: CanonicalService,
    mode: "restore_original" | "release_original",
  ) => interactions.openStackedOriginalAction(this, service, mode);
  closeStackIt = () => interactions.closeStackItAction(this);
  closeAdoptionDialog = () => interactions.closeAdoptionDialogAction(this);
  requestServiceAction = async (
    service: CanonicalService,
    action: GovernedServiceAction,
  ) => interactions.requestServiceActionAction(this, service, action);
  cardActionsForRuntime = (
    runtime: CanonicalService,
    accessUrl: string | undefined,
  ): ServiceCardAction[] =>
    interactions.cardActionsForRuntimeAction(this, runtime, accessUrl);
  requestApplicationAction = async (
    application: ServiceApplication,
    action: ApplicationAction,
  ) => interactions.requestApplicationActionAction(this, application, action);
  cardActionsForApplication = (
    application: ServiceApplication,
  ): ServiceCardAction[] =>
    interactions.cardActionsForApplicationAction(this, application);
  loadRegistryManagement = async () => runLoadRegistryManagement(this);
  refreshRegistryQuietly = (): Promise<void> =>
    runRefreshRegistryQuietly(this, this.bookkeeping);
  openMigration = (service: RegistryService, target?: RegistryServer) =>
    moves.openMigrationAction(this, service, target);
  cancelMigration = () => moves.cancelMigrationAction(this);
  confirmMigration = async (target: RegistryServer) =>
    moves.confirmMigrationAction(this, this.bookkeeping, target);
  startUnwind = async (service: RegistryService) =>
    moves.startUnwindAction(this, this.bookkeeping, service);
  handleRemoveOld = async (serviceId: string) =>
    moves.handleRemoveOldAction(this, this.bookkeeping, serviceId);

  syncSelectedServer() {
    lifecycle.syncSelectedServerAction(this);
  }

  syncCockpit() {
    lifecycle.syncCockpitAction(this);
  }

  syncDetailTerminalAccess() {
    lifecycle.syncDetailTerminalAccessAction(this);
  }

  mount(): () => void {
    return lifecycle.mountServicesController(this, this.bookkeeping);
  }
}

export function createServicesController(options: ServicesControllerOptions) {
  return new ServicesController(options);
}
