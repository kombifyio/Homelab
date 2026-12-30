/** Canonical service read model and managed-service operations. Domain modules live under `./services/`; this entrypoint preserves the public surface. */
// ./services/types
export type {
  ManagedServiceAction,
  AdoptedIncident,
  AdoptedIncidentCause,
  AdoptedIncidentEpisode,
  CanonicalServiceHealth,
  CanonicalPlacementFreshness,
  CanonicalServicePlacement,
  CanonicalServiceMutationLock,
  ServiceCatalogRef,
  ServiceCatalogEvidence,
  ServiceCatalogLogoSource,
  ServiceCatalogLogo,
  ServiceSupport,
  ServiceVendor,
  ServiceClient,
  ApplicationLink,
  ApplicationLinkKind,
  ServiceVersionInfo,
  DatabaseVersionFact,
  ApplicationVersionOffer,
  ApplicationRecommendation,
  ApplicationAdvisory,
  ServicePlacementClass,
} from "./services/types";
export { SERVICE_LOCK_ACTIONS } from "./services/types";

// ./services/stack-it
export type {
  StackItIntegrationOptions,
  StackItAvailability,
  StackItPlanRow,
  StackItPublishedPort,
  StackItPlan,
  StackItPlanOverrides,
  ServiceEnrichment,
  AdoptionDraft,
  AdoptionDraftDecision,
  AdoptionDraftItem,
  AdoptionDraftValue,
  ApplicationAdoptionNotice,
  ApplicationAdoptionSource,
  ApplicationAdoptionPlan,
  ApplicationAdoptionConsent,
  ApplicationAdoptionConsentState,
  ApplicationAdoptionWithdrawal,
  OwnApplicationCheckpoint,
  OwnApplicationAction,
  OwnApplicationFinding,
  OwnApplicationSecurity,
  OwnApplicationMonitoring,
  OwnApplicationProfile,
  OwnApplicationProjection,
  OwnApplicationOperation,
  OwnApplicationExecuteAction,
  OwnApplicationOperationRequest,
  OwnApplicationAnswer,
  OwnApplicationJob,
} from "./services/stack-it";

// ./services/canonical
export type {
  CanonicalService,
  LocalConnectorChange,
  LocalConnectorView,
} from "./services/canonical";
export {
  getCanonicalService,
  isManagedHomeAssistant,
  readLocalConnector,
  submitLocalConnectorReview,
} from "./services/canonical";

// ./services/normalize
export { parsePlacementClass } from "./services/normalize";

// ./services/applications
export type {
  ServiceApplicationAccess,
  ServiceApplication,
  ServiceRowRejection,
  ServiceRowsResult,
} from "./services/applications";
export {
  listServiceApplicationsReport,
  listServiceApplications,
  getServiceApplication,
  listCanonicalServicesReport,
  listCanonicalServices,
} from "./services/applications";

// ./services/managed
export type {
  AutomaticUpdateHold,
  ManagedServiceActionResponse,
  GovernedActionCard,
  ManagedServiceLogEntry,
  ManagedServiceLogsResponse,
  ManagedServiceLogOptions,
  ApplicationUpdateSelection,
  ApplicationUpdateOutcome,
  CuratedManagedAppEntry,
  ManagedMigrationEligibility,
  ManagedMigrationPlanStep,
  ManagedMigrationWorkloadReceipt,
  ManagedMigrationPlan,
  PlanManagedMigrationOptions,
} from "./services/managed";
export {
  getAutomaticUpdateHolds,
  releaseAutomaticUpdateHold,
  getGovernedActionCard,
  runManagedServiceAction,
  getManagedServiceLogs,
  getManagedMigrationEligibility,
  planManagedMigration,
} from "./services/managed";

// ./services/adoption
export {
  setOwnApplicationProfile,
  startOwnApplicationOperation,
  readOwnApplicationOperation,
  executeOwnApplicationOperation,
  prepareApplicationAdoption,
  getServiceEnrichment,
  readAdoptionDraft,
  readApplicationAdoption,
  executeApplicationAdoption,
  withdrawApplicationAdoption,
  readAdoptionConsent,
  approveAdoptionConsent,
  narrowAdoptionConsent,
  releaseApplicationAdoption,
  resolveStackedOriginal,
} from "./services/adoption";

// ./services/expected-effect
export type {
  ExpectedEffectEntity,
  ExpectedEffectState,
  ExpectedEffectTarget,
  ExpectedEffectValue,
} from "./services/expected-effect";
export {
  confirmExpectedEffect,
  readExpectedEffect,
  removeExpectedEffect,
} from "./services/expected-effect";

// ./services/local-read
export type {
  LocalReadConnection,
  LocalReadOffer,
  LocalReadState,
  LocalReadStatus,
} from "./services/local-read";
export {
  connectLocalRead,
  offerLocalRead,
  readLocalRead,
  removeLocalRead,
} from "./services/local-read";
