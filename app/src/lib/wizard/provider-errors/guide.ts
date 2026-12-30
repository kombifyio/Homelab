import { tr } from "#lib/i18n.svelte.js";
import { setupGuide } from "./setup-guide.js";

/**
 * Error troubleshooting guide for common Unifier errors
 */
export interface TroubleshootingEntry {
  message: string;
  details: string;
  steps: string[];
}

export const ERROR_TROUBLESHOOTING = {
  ...setupGuide,
  homelab_restarted: {
    get message() {
      return tr("ui.providerErrors.homelabRestarted");
    },
    get details() {
      return tr("ui.providerErrors.homelabRestartedDetails");
    },
    steps: [],
  },
  stackkit_apply_stalled: {
    get message() {
      return tr("ui.providerErrors.setupStoppedResponding");
    },
    get details() {
      return tr("ui.providerErrors.setupStoppedRespondingDetails");
    },
    get steps() {
      return [
        tr("ui.providerErrors.setupStoppedRespondingRestart"),
        tr("ui.providerErrors.setupStoppedRespondingRepeats"),
      ];
    },
  },
  stackkit_apply_timeout: {
    get message() {
      return tr("ui.providerErrors.setupTookTooLong");
    },
    get details() {
      return tr("ui.providerErrors.setupTookTooLongDetails");
    },
    get steps() {
      return [
        tr("ui.providerErrors.setupStoppedRespondingRestart"),
        tr("ui.providerErrors.setupTookTooLongConnection"),
      ];
    },
  },
  stackkit_rollout_failed: {
    get message() {
      return tr("ui.providerErrors.stackkitRolloutCouldNotBe");
    },
    get details() {
      return tr("ui.providerErrors.stackkitRolloutCouldNotBeDetails");
    },
    get steps() {
      return [
        tr("ui.providerErrors.setupStoppedRespondingRestart"),
        tr("ui.providerErrors.setupStoppedRespondingRepeats"),
      ];
    },
  },
  database_error: {
    get message() {
      return tr("ui.providerErrors.databaseError");
    },
    get details() {
      return tr("ui.providerErrors.theConfigurationCouldNotBe");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkThatThePocketBaseDatabase"),
        tr("ui.providerErrors.verifyWritePermissionsForThe"),
        tr("ui.providerErrors.withDockerEnsureTheVolume"),
        tr("ui.providerErrors.tryRestartingTheKombifyHomelab"),
      ];
    },
  },
  unifier_error: {
    get message() {
      return tr("ui.providerErrors.unifierProcessingError");
    },
    get details() {
      return tr("ui.providerErrors.theConfigurationCouldNotBe2");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkThatCUEIsInstalled"),
        tr("ui.providerErrors.reviewTheLogsWithDocker"),
        tr("ui.providerErrors.validateTheStackSpecYaml"),
        tr("ui.providerErrors.forPersistentErrorsCreateA"),
      ];
    },
  },
  service_conflict: {
    get message() {
      return tr("ui.providerErrors.serviceConflictDetected");
    },
    get details() {
      return tr("ui.providerErrors.theSelectedServicesHaveConflicting");
    },
    get steps() {
      return [
        tr("ui.providerErrors.disableConflictingServices"),
        tr("ui.providerErrors.checkPortConflictsInThe"),
        tr("ui.providerErrors.forVPNServicesOnlyOne"),
        tr("ui.providerErrors.forMonitoringVictoriaMetricsRetentionRequires"),
      ];
    },
  },
  managed_runtime_decommission_failed: {
    get message() {
      return tr("ui.providerErrors.thisDeploymentCouldNotBe");
    },
    get details() {
      return tr("ui.providerErrors.theTeardownStoppedBecauseHomelab");
    },
    get steps() {
      return [
        tr("ui.providerErrors.openTheLatestDestroyJob"),
        tr("ui.providerErrors.checkWhetherTheServerStill"),
        tr("ui.providerErrors.useTheServerSForce"),
      ];
    },
  },
  provider_deletion_pending: {
    get message() {
      return tr("ui.providerErrors.serverNotDeletedYet");
    },
    get details() {
      return tr("ui.providerErrors.serverNotDeletedYetBody");
    },
    steps: [],
  },
  backup_copy_not_finished: {
    get message() {
      return tr("ui.providerErrors.backupCopyNotFinished");
    },
    get details() {
      return tr("ui.providerErrors.backupCopyNotFinishedBody");
    },
    steps: [],
  },
  server_getting_ready: {
    get message() {
      return tr("ui.providerErrors.serverGettingReady");
    },
    get details() {
      return tr("ui.providerErrors.serverGettingReadyBody");
    },
    steps: [],
  },
  managed_runtime_pending: {
    get message() {
      return tr("ui.providerErrors.managedRuntimeIsNotReady");
    },
    get details() {
      return tr("ui.providerErrors.theVMLeaseHasNot");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkTheVMLeaseEnrollment"),
        tr("ui.providerErrors.checkWhetherTheProviderCreated"),
        tr("ui.providerErrors.retryCreationOnlyAfterThe"),
      ];
    },
  },
  managed_runtime_bootstrap_failed: {
    get message() {
      return tr("ui.providerErrors.managedRuntimeCouldNotBe");
    },
    get details() {
      return tr("ui.providerErrors.theVMIsReachableBut");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkTheProviderPortalTo"),
        tr("ui.providerErrors.checkCloudInitDockerStatus"),
        tr("ui.providerErrors.retryCreationOnlyAfterSSH"),
      ];
    },
  },
  managed_runtime_provider_error: {
    get message() {
      return tr("ui.providerErrors.managedRuntimeCouldNotBe2");
    },
    get details() {
      return tr("ui.providerErrors.theCloudProviderRejectedOr");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkTheProviderErrorCode"),
        tr("ui.providerErrors.waitForRateLimitsOr"),
        tr("ui.providerErrors.checkTheLifecycleReceiptAnd"),
        tr("ui.providerErrors.ifProviderSupportIsRequired"),
      ];
    },
  },
  unknown_error: {
    get message() {
      return tr("ui.providerErrors.unexpectedError");
    },
    get details() {
      return tr("ui.providerErrors.anUnknownErrorOccurred");
    },
    get steps() {
      return [
        tr("ui.providerErrors.reloadThePageAndTry"),
        tr("ui.providerErrors.reviewTheServerLogs"),
      ];
    },
  },
} satisfies Record<string, TroubleshootingEntry>;
