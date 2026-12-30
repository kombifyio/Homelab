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
import type { containerTerminalTarget } from "#lib/services/application-access.js";
import type { ApplicationAction } from "#lib/services/application-actions.js";
import type { ServiceActionTracker } from "#lib/services/service-action-tracker.svelte.js";
import type { InstalledUseCasesByStack } from "#lib/services/use-case-owner.js";
import type { ServiceDetailTab } from "@kombiverselabs/ui/service";
import type {
  BoardMove,
  ContainerTerminalState,
  RuntimeServiceRow,
  ServerAccessEntry,
  ServicesTab,
  StackItModalState,
} from "../types.js";

export interface ServicesControllerOptions {
  getPlacementClassesOn: () => boolean;
  getTerminalFactsOn: () => boolean;
}

export interface ServicesPlacementContext {
  servers: RegistryServer[];
  kitDeployments: ServiceRegistryPayload["kit_deployments"];
}

/** Plain non-reactive bookkeeping kept alongside the controller's runes state. */
export interface ServicesControllerBookkeeping {
  servicesPageActive: boolean;
  // Registry reads run one at a time. A trigger while one runs queues one more
  // read after it; a local change of `registry` (registryChanges) during a
  // read discards that read's answer, which predates the change.
  registryRefresh: Promise<void> | null;
  registryRefreshAgain: boolean;
  registryChanges: number;
}

export function createServicesControllerBookkeeping(): ServicesControllerBookkeeping {
  return {
    servicesPageActive: false,
    registryRefresh: null,
    registryRefreshAgain: false,
    registryChanges: 0,
  };
}

/** Readonly view of base reactive `$state` fields (no deriveds, so no TS7022 cycles). */
export interface ServicesStateHost {
  readonly registry: ServiceRegistryPayload;
  readonly canonicalServices: CanonicalService[];
  readonly canonicalServers: CanonicalServer[];
  readonly serviceApplications: ServiceApplication[];
  readonly installedUseCases: InstalledUseCasesByStack | null;
  readonly statusFilter: string;
  readonly selectedKitDeploymentId: string;
  readonly detailServiceId: string | null;
  readonly serverAccessById: Record<string, ServerAccessEntry>;
  readonly boardMoves: Record<string, BoardMove>;
  readonly unwindSubmitting: Record<string, boolean>;
  readonly unwindFailures: Record<string, MessageKey>;
  readonly cockpitState: CockpitRefreshState;
  readonly tracker: ServiceActionTracker;
}

export interface ServicesInteractionHost {
  activeTab: ServicesTab;
  actionError: string | null;
  detailTab: ServiceDetailTab;
  detailServiceId: string | null;
  containerTerminal: ContainerTerminalState | null;
  serverAccessById: Record<string, ServerAccessEntry>;
  adoptionService: CanonicalService | null;
  releaseAdoption: boolean;
  stackIt: StackItModalState | null;
  readonly registry: ServiceRegistryPayload;
  readonly canonicalServices: CanonicalService[];
  readonly runtimeServiceRows: RuntimeServiceRow[];
  readonly tracker: ServiceActionTracker;
  readonly openServiceSheet: (
    serviceId: string,
    tab?: ServiceDetailTab,
  ) => void;
  readonly closeServiceSheet: () => void;
  readonly openMigration: (
    service: RegistryService,
    target?: RegistryServer,
  ) => void;
  readonly openAdoptionDialog: (
    service: CanonicalService,
    release: boolean,
  ) => void;
  readonly openContainerTerminal: (
    runtime: CanonicalService,
    serverName: string,
  ) => Promise<void>;
  readonly startUnwind: (service: RegistryService) => Promise<void>;
  readonly requestServiceAction: (
    service: CanonicalService,
    action: GovernedServiceAction,
  ) => Promise<void>;
  readonly requestApplicationAction: (
    application: ServiceApplication,
    action: ApplicationAction,
  ) => Promise<void>;
}

export interface ServicesLoaderHost {
  registry: ServiceRegistryPayload;
  canonicalServices: CanonicalService[];
  canonicalServers: CanonicalServer[];
  serviceApplications: ServiceApplication[];
  loading: boolean;
  inventoryLoading: boolean;
  registryError: string | null;
  inventoryError: string | null;
  inventoryRejected: ServiceRowRejection[];
  installedUseCases: InstalledUseCasesByStack | null;
  selectedKitDeploymentId: string;
  boardMoves: Record<string, BoardMove>;
  unwindFailures: Record<string, MessageKey>;
  cockpitState: CockpitRefreshState;
}

export interface ServicesMigrationHost {
  registry: ServiceRegistryPayload;
  saving: boolean;
  actionError: string | null;
  boardMoves: Record<string, BoardMove>;
  moveSource: RegistryService | null;
  moveTarget: RegistryServer | null;
  moveSubmitting: boolean;
  moveFailure: string | null;
  moveFailureKey: MessageKey;
  unwindSubmitting: Record<string, boolean>;
  unwindFailures: Record<string, MessageKey>;
  readonly refreshRegistryQuietly: () => Promise<void>;
}

export interface ServicesLifecycleHost extends ServicesLoaderHost {
  actionError: string | null;
  selectedServerId: string;
  detailServiceId: string | null;
  readonly runtimeServiceRows: RuntimeServiceRow[];
  readonly detailOpen: boolean;
  readonly detailTerminal: ReturnType<typeof containerTerminalTarget>;
  readonly tracker: ServiceActionTracker;
  readonly syncServiceSheetFromLocation: () => void;
  readonly ensureServerAccess: (serverId: string) => void;
  readonly openAdoptionDialog: (
    service: CanonicalService,
    release: boolean,
  ) => void;
  readonly openContainerTerminal: (
    runtime: CanonicalService,
    serverName: string,
  ) => Promise<void>;
  readonly openMigration: (
    service: RegistryService,
    target?: RegistryServer,
  ) => void;
  readonly refreshRegistryQuietly: () => Promise<void>;
}
