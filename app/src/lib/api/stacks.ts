/**
 * kombify-Homelab API - StackKit deployment compatibility module
 *
 * The backend still exposes the legacy `/stacks` routes. Canonical consumers
 * use StackKit deployment names here; legacy names remain aliases at this one
 * boundary until the route contract can be retired.
 */

// StackKit deployment types
export type {
  KitDeployment,
  KitDeploymentFederationLink,
  KitDeploymentMemberConfirmation,
  StackJobAcceptedResponse,
  StackKitLifecycleOperation,
  StackKitBackupOperation,
  StackKitLifecycleRequest,
  StackKitLifecycleAcceptedResponse,
  ResumeStackEnrollmentRequest,
  ResumeRemoteEnrollmentRequest,
  ResumeRemoteEnrollmentResponse,
  StackRolloutContinuationResponse,
  RetryStackRolloutRequest,
  PrivilegedRouteNotice,
  PrivilegedRouteOption,
  StackSpecFieldChange,
  PrivilegedRouteDecision,
  SavedSetupDecision,
  RepairStackComponentRequest,
  RepairStackComponentResponse,
  StackPruneCandidate,
  StackPruneResponse,
  MonthlyRuntimePackage,
  ManagedServerLocation,
  MonthlyRuntimeOffering,
  MonthlyRuntimeStatus,
  MonthlyRuntimeActionOptions,
  DeployStackFirstSetupRequest,
  DeployStackSettlementRequest,
  ServerDisposition,
  CopiesWarningVersion,
  DestroyStackOptions,
  OfflineStackServer,
  ModernTeardownStepState,
  ModernTeardownServer,
} from "./stacks/types";
export { COPIES_WARNING_VERSION } from "./stacks/types";

// StackKit lifecycle and backup operations
export type {
  RemoteCopyCapDenialReason,
  RemoteCopyCapSummary,
  ServerBackupInventoryServer,
  ServerBackupRemoteCopySummary,
  ServerBackupScheduleSummary,
  StackKitRecoveryPoint,
  StackKitOffsiteCopy,
  StackKitStagedRestore,
  StackKitRestoreBinding,
  StackKitRestoreAdmission,
  StackKitRestoreOutcome,
} from "./stacks/backups";
export {
  REMOTE_COPY_CAP_DENIAL_REASONS,
  isRemoteCopyCapDenialReason,
  getServerBackupInventory,
  extractRemoteCopyCapSummary,
  formatRemoteCopyStorageBytes,
  stackKitBackupResultMatchesScope,
  stackKitRecoveryPoints,
  stackKitOffsiteCopy,
  stackKitRestoreRequestDigest,
  stackKitRestoreNotAdmitted,
  stackKitStagedRestore,
  stackKitRestoreAdmission,
  stackKitRestoreOutcome,
  runStackKitLifecycleOperation,
} from "./stacks/backups";
export {
  stackKitRecoveryReceipts,
  type RecoveryKind,
  type RecoveryKindReceipt,
  type RecoveryReceipts,
} from "./stacks/recovery-receipts";

// Stack operations and server payloads
export type {
  StackMetricValue,
  StackServerHealth,
  StackServerAddress,
  StackServerEndpoint,
  StackServerStackKit,
  StackOperationServer,
  StackOperationServerWire,
  StackOperationService,
  StackReadiness,
  StackNextStep,
  StackOperationKPIs,
  StackOperationMonitoring,
  StackOperationAlert,
  StackLatestFailure,
  StackRuntimeLifecyclePhase,
  StackRuntimeLifecycle,
  StackOperationsJob,
  StackOperationsPayload,
  StackCustodyLease,
  StackServerDetailsPayload,
  StackServerCheck,
  AssignStackWorkerResponse,
} from "./stacks/operations";
export {
  normalizeStackOperationServer,
  getStackOperations,
  getStackServerDetails,
  assignStackWorker,
} from "./stacks/operations";

// Stack deployment lifecycle functions
export {
  confirmSavedSetup,
  listKitDeployments,
  getKitDeployment,
  planOrphanCleanup,
  applyOrphanCleanup,
  confirmCloudServerAtHome,
  deployStack,
  provisionStack,
  resumeStackEnrollment,
  resumeRemoteEnrollment,
  retryStackRollout,
  repairStackComponent,
  destroyStack,
  serverDispositionFromDestroyError,
  offlineServersFromDestroyError,
  guardServersFromDestroyError,
  isManagedDeployment,
  isModernDeployment,
  modernTeardownFromResult,
  homeAddressKeptFromResult,
  keptAddressFromDestroyError,
} from "./stacks/deploy";

// Managed monthly-runtime functions
export type {
  AddManagedRuntimeServerRequest,
  AddManagedRuntimeServerResponse,
  MonthlyRuntimeCleanupReadback,
  ManagedServerAllowance,
  ManagedProviderAvailability,
  ManagedCreationPause,
} from "./stacks/runtime";
export {
  addManagedRuntimeServer,
  startMonthlyRuntime,
  stopMonthlyRuntime,
  decommissionMonthlyRuntime,
  reconnectMonthlyRuntime,
  getMonthlyRuntimeSSHInfo,
  forceDecommissionMonthlyRuntime,
  resolveMonthlyRuntimeCustody,
  getMonthlyRuntimeCleanupReadback,
  recreateMonthlyRuntime,
  readManagedServerAllowance,
  getMonthlyRuntimeOfferings,
  getManagedCreationPause,
} from "./stacks/runtime";

// Stack-spec import/export
export type {
  ImportValidationError,
  ImportValidationResult,
  ImportResult,
  ExportResult,
} from "./stacks/spec";
export {
  validateKombinationImport,
  importKombinationSpec,
  exportKombinationSpec,
} from "./stacks/spec";
