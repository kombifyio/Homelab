import type { HomelabView } from "#lib/api/homelab.js";
import type { CanonicalServer } from "#lib/api/registry.js";
import type { CanonicalService } from "#lib/api/services.js";
import type {
  StackCustodyLease,
  StackOperationsPayload,
} from "#lib/api/stacks.js";
import type { ActiveWizardRun } from "#lib/api/wizardRuns.js";
import type { NodeView } from "#lib/dashboard/homelab-model.js";
import type { MessageKey } from "#lib/i18n.svelte.js";
import type { DashboardServer } from "#lib/server-card-adapter.js";
import type { StackIdentity } from "#lib/stores/stackIdentity.js";
import type { ServerOutcome } from "#lib/support/server-outcome.js";
import type { DashboardPeopleLoader } from "../people-loader.svelte.js";
import type {
  DashboardOperations,
  FailedCleanupAction,
  ReconnectOutcome,
  StackDashboardItem,
} from "../types.js";

export interface HomelabDashboardControllerOptions {
  getStackIdentity: () => StackIdentity | null;
  getWizardRunTitleKey: (run: ActiveWizardRun) => MessageKey;
}

/** Plain non-reactive bookkeeping kept alongside the controller's runes state. */
export interface ControllerBookkeeping {
  readonly operationsByDeployment: Map<string, StackOperationsPayload>;
  operationsDeploymentKey: string;
  loadRetryAttempt: number;
  loadRetryTimer: ReturnType<typeof setTimeout> | null;
  refreshInterval: ReturnType<typeof setInterval> | null;
  refreshInFlight: boolean;
  // Reads overlap: a load, the timer and an action can each have one on its
  // way. An answer is shown only while nothing asked for later is shown yet.
  operationsReadsStarted: number;
  operationsReadShown: number;
  inventoryReadsStarted: number;
  inventoryReadShown: number;
}

export function createControllerBookkeeping(): ControllerBookkeeping {
  return {
    operationsByDeployment: new Map<string, StackOperationsPayload>(),
    operationsDeploymentKey: "",
    loadRetryAttempt: 0,
    loadRetryTimer: null,
    refreshInterval: null,
    refreshInFlight: false,
    operationsReadsStarted: 0,
    operationsReadShown: 0,
    inventoryReadsStarted: 0,
    inventoryReadShown: 0,
  };
}

export interface DashboardInventoryHost {
  readonly operations: DashboardOperations | null;
  readonly operationsFromCache: boolean;
  readonly operationsError: string | null;
  readonly operationsEvidenceFresh: boolean;
  readonly showRuntimeProgress: boolean;
  readonly currentRuntimePhase:
    | NonNullable<DashboardOperations["runtimeLifecycle"]>["phases"][number]
    | undefined;
  readonly deployments: StackDashboardItem[];
  readonly singleDeployment: StackDashboardItem | null;
  readonly deploymentIds: ReadonlySet<string>;
  readonly homelab: HomelabView | null;
  readonly canonicalServers: CanonicalServer[];
  readonly canonicalServices: CanonicalService[];
  readonly canonicalInventoryUnavailable: boolean;
  readonly canonicalInventoryResolved: boolean;
  readonly canonicalInventoryAuthoritative: boolean;
  readonly operationDashboardServers: DashboardServer[];
  readonly dashboardServers: DashboardServer[];
  readonly canonicalOnlyServers: CanonicalServer[];
  readonly dashboardServiceCount: number;
  readonly askedRestoreId: string;
  readonly restoreStates: Record<string, string>;
}

export interface DashboardPresentationHost {
  readonly homelabResolved: boolean;
  readonly homelab: HomelabView | null;
  readonly deployments: StackDashboardItem[];
  readonly singleDeployment: StackDashboardItem | null;
  readonly operations: DashboardOperations | null;
  readonly operationsResolved: boolean;
  readonly operationsError: string | null;
  readonly operationsFromCache: boolean;
  readonly operationsUnreachable: boolean;
  readonly operationsEvidenceFresh: boolean;
  readonly showRuntimeProgress: boolean;
  readonly showLatestFailurePanel: boolean;
  readonly latestFailureDeployment: StackDashboardItem | null;
  readonly latestFailureOutcome: ServerOutcome | null;
  readonly latestFailureSummary: string;
  readonly failedCleanupAction: FailedCleanupAction | null;
  readonly custodyLeases: StackCustodyLease[];
  readonly dashboardServers: DashboardServer[];
  readonly canonicalOnlyServers: CanonicalServer[];
  readonly canonicalServers: CanonicalServer[];
  readonly canonicalInventoryResolved: boolean;
  readonly canonicalInventoryUnavailable: boolean;
  readonly dashboardConnectedServerCount: number;
  readonly hasServerInventory: boolean;
  readonly bannerHosted: boolean;
  readonly showStrata: boolean;
  readonly completeListShown: boolean;
  readonly nodeViews: NodeView[];
  readonly wizardRunNotice: ActiveWizardRun | null;
  readonly wizardRunNodeKey: string | null;
  readonly restoreCoversRollout: boolean;
  readonly runtimeJobServer: DashboardServer | null;
  readonly failureServer: DashboardServer | null;
  readonly rolloutStep: string | undefined;
  readonly deletionRetriesByItself: boolean;
  readonly operationsUnavailableOutcome: ServerOutcome | null;
  readonly reviewStartDeployment: StackDashboardItem | null;
  readonly reconnectOutcome: ReconnectOutcome | null;
  readonly decommissionError: string | null;
  readonly sessionRenewalRequired: boolean;
  readonly error: string | null;
  readonly dataStale: boolean;
  readonly quickActions: { readonly error: string | null };
  readonly serviceSheet: { readonly serviceId: string | null };
  readonly addServerHref: () => string;
}

export interface DashboardLoaderHost {
  loading: boolean;
  operationsResolved: boolean;
  error: string | null;
  dataStale: boolean;
  loadRetryAt: number | null;
  loadRetrySeconds: number | null;
  sessionRenewalRequired: boolean;
  sessionRenewalBodyKey: MessageKey | undefined;
  operations: DashboardOperations | null;
  operationsFromCache: boolean;
  canonicalServers: CanonicalServer[];
  canonicalServices: CanonicalService[];
  canonicalInventoryUnavailable: boolean;
  canonicalInventoryResolved: boolean;
  operationsError: string | null;
  operationsUnreachable: boolean;
  deployments: StackDashboardItem[];
  homelab: HomelabView | null;
  homelabResolved: boolean;
  activeWizardRun: ActiveWizardRun | null;
  readonly homelabName: string | null | undefined;
  readonly showRuntimeProgress: boolean;
  readonly memberConfirmationOpen: boolean;
  readonly people: DashboardPeopleLoader;
  readonly load: () => Promise<void>;
  readonly refreshDashboardContext: () => Promise<void>;
}

export interface DashboardActionHost {
  error: string | null;
  assigningWorkerId: string | null;
  cleaningCustodyLeaseId: string | null;
  reconnectingLeaseId: string | null;
  reconnectOutcome: ReconnectOutcome | null;
  resolvingCustodyLeaseId: string | null;
  decommissionError: string | null;
  retryingOperations: boolean;
  rolloutLoading: boolean;
  confirmStarting: string | null;
  confirmError: string | null;
  readonly deployments: StackDashboardItem[];
  readonly singleDeployment: StackDashboardItem | null;
  readonly operations: DashboardOperations | null;
  readonly operationsError: string | null;
  readonly operationsEvidenceFresh: boolean;
  readonly canRollout: boolean;
  readonly reviewStartDeployment: StackDashboardItem | null;
  readonly failedCleanupAction: FailedCleanupAction | null;
  readonly memberConfirmationOpen: boolean;
  readonly load: () => Promise<void>;
  readonly decommissionCustodyLease: (
    leaseId: string | undefined,
  ) => Promise<void>;
  readonly resolveCustodyLease: (lease: StackCustodyLease) => Promise<void>;
}
