import { tr } from "#lib/i18n.svelte.js";

export const setupGuide = {
  homelab_unreachable: {
    get message() {
      return tr("connect.reach.title");
    },
    get details() {
      return tr("connect.reach.sameNetwork");
    },
    get steps() {
      return [tr("connect.reach.windows"), tr("connect.reach.rented")];
    },
  },
  ssh_not_reachable: {
    get message() {
      return tr("ui.providerErrors.sshNotReachable");
    },
    get details() {
      return tr("ui.providerErrors.sshNotReachableBody");
    },
    get steps() {
      return [tr("ui.providerErrors.sshNotReachableStep")];
    },
  },
  ssh_host_key_changed: {
    get message() {
      return tr("ui.providerErrors.sshHostKeyChanged");
    },
    get details() {
      return tr("ui.providerErrors.sshHostKeyChangedBody");
    },
    get steps() {
      return [tr("ui.providerErrors.sshHostKeyChangedStep")];
    },
  },
  ssh_sudo_refused: {
    get message() {
      return tr("ui.providerErrors.sshSudoRefused");
    },
    get details() {
      return tr("ui.providerErrors.sshSudoRefusedBody");
    },
    get steps() {
      return [tr("ui.providerErrors.sshSudoRefusedStep")];
    },
  },
  ssh_rejected: {
    get message() {
      return tr("ui.providerErrors.sshRejected");
    },
    get details() {
      return tr("ui.providerErrors.sshRejectedBody");
    },
    get steps() {
      return [tr("ui.providerErrors.sshRejectedStep")];
    },
  },
  invalid_stackspec_privileged_route: {
    get message() {
      return tr("creation.failure.cause.privilegedRoute.title");
    },
    get details() {
      return tr("creation.failure.cause.privilegedRoute.body");
    },
    get steps() {
      return [
        tr("creation.failure.cause.privilegedRoute.stepReview"),
        tr("creation.failure.cause.privilegedRoute.stepRetry"),
      ];
    },
  },
  invalid_stackspec_retired_platform: {
    get message() {
      return tr("creation.failure.cause.retiredPlatform.title");
    },
    get details() {
      return tr("creation.failure.cause.retiredPlatform.body");
    },
    get steps() {
      return [
        tr("creation.failure.cause.retiredPlatform.stepReopen"),
        tr("creation.failure.contactSupport"),
      ];
    },
  },
  invalid_stackspec: {
    get message() {
      return tr("creation.failure.cause.invalidSpec.title");
    },
    get details() {
      return tr("creation.failure.cause.invalidSpec.body");
    },
    get steps() {
      return [
        tr("creation.failure.cause.invalidSpec.stepReview"),
        tr("creation.failure.contactSupport"),
      ];
    },
  },
  validation_failed: {
    get message() {
      return tr("ui.providerErrors.configurationCouldNotBeValidated");
    },
    get details() {
      return tr("ui.providerErrors.theSubmittedConfigurationContainsInvalid");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkThatTheSubmittedValues"),
        tr("ui.providerErrors.makeSureAStackKitWas"),
        tr("ui.providerErrors.checkThatTheStackName"),
        tr("ui.providerErrors.forAuthenticationErrorsMakeSure"),
      ];
    },
  },
  network_error: {
    get message() {
      return tr("ui.providerErrors.networkErrorWhileSaving");
    },
    get details() {
      return tr("ui.providerErrors.theKombifyHomelabServerCould");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkYourInternetConnection"),
        tr("ui.providerErrors.makeSureTheKombifyHomelab"),
        tr("ui.providerErrors.checkThatPort5260Is"),
        tr("ui.providerErrors.withDockerUseDockerPs"),
      ];
    },
  },
  stackkit_files_missing: {
    get message() {
      return tr("ui.providerErrors.stackkitFilesMissing");
    },
    get details() {
      return tr("ui.providerErrors.aStackKitWasSelectedE");
    },
    get steps() {
      return [
        tr("ui.providerErrors.withDockerRebuildTheImage"),
        tr("ui.providerErrors.checkTheServerLogsDocker"),
        tr("ui.providerErrors.ifRunningTheBinaryOutside"),
        tr("ui.providerErrors.verifyTheStackKitDirectoryExists"),
      ];
    },
  },
  stackkit_artifact_generation: {
    get message() {
      return tr("ui.providerErrors.stackkitArtifactsCouldNotBe");
    },
    get details() {
      return tr("ui.providerErrors.theManagedVMWasPrepared");
    },
    get steps() {
      return [
        tr("ui.providerErrors.doNotCreateAnotherProvider"),
        tr("ui.providerErrors.checkTheErrorDetailsFor"),
        tr("ui.providerErrors.resolveTheKombifyMeOr"),
      ];
    },
  },
  stackkit_not_found: {
    get message() {
      return tr("ui.providerErrors.noMatchingStackKitFound");
    },
    get details() {
      return tr("ui.providerErrors.noCompatibleStackKitIsAvailable");
    },
    get steps() {
      return [
        tr("ui.providerErrors.trySelectingFewerServices"),
        tr("ui.providerErrors.switchToADifferentAccess"),
        tr("ui.providerErrors.checkThatStackKitFilesAre"),
        tr("ui.providerErrors.forCustomStackKitsValidateThe"),
      ];
    },
  },
  wizard_projection_rejected: {
    get message() {
      return tr("ui.providerErrors.thisNodeCouldNotBe");
    },
    get details() {
      return tr("ui.providerErrors.theAdditionalNodeIntentCould");
    },
    get steps() {
      return [
        tr("ui.providerErrors.retryAdditionalNodeAFoundation"),
        tr("ui.providerErrors.ifThisIsANew"),
      ];
    },
  },
  stackspec_v1_rejected: {
    get message() {
      return tr("ui.providerErrors.thisDeploymentIsNotArchitecture");
    },
    get details() {
      return tr("ui.providerErrors.stackkitsOnlyAcceptsAnArchitecture");
    },
    get steps() {
      return [
        tr("ui.providerErrors.foundANewKitFor"),
        tr("ui.providerErrors.doNotRetryAdditionalNode"),
        tr("ui.providerErrors.ifThisIsANew2"),
      ];
    },
  },
  stackkit_identity_handoff_missing: {
    get message() {
      return tr(
        "ui.stacksCreatingCreationLease.stackkitIdentityHandoffIsMissing",
      );
    },
    get details() {
      return tr("ui.providerErrors.theRolloutDidNotReturn");
    },
    get steps() {
      return [
        tr("ui.providerErrors.checkTheRuntimeActionResponse"),
        tr("ui.providerErrors.checkTheRuntimeActionResponse2"),
        tr("ui.providerErrors.checkTheRuntimeActionResponse3"),
        tr("ui.providerErrors.retryOnlyAfterTheStackKit"),
      ];
    },
  },
  stackkit_origin_certificate_failed: {
    get message() {
      return tr("ui.providerErrors.originCertificateFailed");
    },
    get details() {
      return tr("ui.providerErrors.originCertificateFailedDetails");
    },
    get steps() {
      return [
        tr("ui.providerErrors.originCertificateRestartReusesServer"),
        tr("ui.providerErrors.originCertificateIfItRepeats"),
      ];
    },
  },
};
