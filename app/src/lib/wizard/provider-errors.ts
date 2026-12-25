import { tr } from "#lib/i18n.svelte.js";
/**
 * kombify-Homelab Provider Error Classification
 *
 * Parsing, classification, and user-facing detail rendering for Unifier and
 * managed-runtime/cloud-provider errors. Split out of tasks.ts so the error
 * domain language lives in one focused module that task-updates.ts consumes.
 */

/**
 * Error troubleshooting guide for common Unifier errors
 */
interface TroubleshootingEntry {
  message: string;
  details: string;
  steps: string[];
}

export const ERROR_TROUBLESHOOTING = {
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

export interface ManagedRuntimeProviderErrorInfo {
  provider?: string;
  providerLabel?: string;
  code?: string;
  category?: string;
  retryHint?: string;
  summary?: string;
  isProviderError: boolean;
}

export const PROVIDER_ERROR_CODE_PATTERN = /\b[A-Z][A-Z0-9]+-\d+(?:-\d+)+\b/;

/**
 * Ordered substring buckets that map a provider error to a category + retry
 * hint. The FIRST bucket whose substrings appear in the combined error text
 * wins, mirroring the original if/else-if order. Encapsulating them as data
 * keeps {@link parseManagedRuntimeProviderError} flat.
 */
interface ProviderErrorCategory {
  category: string;
  retryHint: string;
  any: string[];
}

export const PROVIDER_ERROR_CATEGORIES: ProviderErrorCategory[] = [
  {
    category: "provider_throttle",
    retryHint: "retry_after_provider_cooldown",
    get any() {
      return [
        "vdc-5-1091",
        tr("ui.providerErrors.tooManyRecentCreateAnd"),
        tr("ui.providerErrors.tooManyRecentCreateDelete"),
        "rate limit",
        "rate-limit",
        "ratelimit",
        "throttl",
      ];
    },
  },
  {
    category: "provider_quota",
    retryHint: "free_provider_resources",
    any: [
      "vdc-5-1051",
      "vdc-5-1062",
      "would be exhausted",
      "personal limit",
      "quota exceeded",
      "quota exhausted",
      "insufficient quota",
    ],
  },
  {
    category: "provider_auth",
    retryHint: "contact_provider_support",
    any: [
      "unauthorized",
      "forbidden",
      "invalid credential",
      "invalid api key",
      "authentication failed",
    ],
  },
  {
    category: "provider_conflict",
    retryHint: "contact_provider_support",
    get any() {
      return [
        "service conflict",
        "already exists",
        tr("ui.providerErrors.nameIsAlreadyInUse"),
        "resource conflict",
      ];
    },
  },
];

// classifyProviderError maps the combined error text to a category + retry hint.
// hasProviderSignal carries the provider/code/"simulate enroll" fallback the
// original chain applied when no substring bucket matched.
export function classifyProviderError(
  combined: string,
  hasProviderSignal: boolean,
): { category: string; retryHint: string } {
  for (const rule of PROVIDER_ERROR_CATEGORIES) {
    if (containsAny(combined, rule.any)) {
      return { category: rule.category, retryHint: rule.retryHint };
    }
  }
  if (hasProviderSignal) {
    return { category: "provider_error", retryHint: "" };
  }
  return { category: "", retryHint: "" };
}

// resolveProviderErrorCode returns the first provider-error code found in the
// raw message, falling back to the cleaned summary.
function resolveProviderErrorCode(raw: string, summary: string): string {
  return (
    raw.match(PROVIDER_ERROR_CODE_PATTERN)?.[0] ??
    summary.match(PROVIDER_ERROR_CODE_PATTERN)?.[0] ??
    ""
  );
}

export function parseManagedRuntimeProviderError(
  message: string,
): ManagedRuntimeProviderErrorInfo {
  const raw = message.trim();
  const lower = raw.toLowerCase();
  const summary = stripProviderErrorPrefixes(extractNestedProviderMessage(raw));
  const combined = `${lower}\n${summary.toLowerCase()}`;
  const provider = providerFromError(raw);
  const code = resolveProviderErrorCode(raw, summary);

  const hasProviderSignal = Boolean(
    provider || code || lower.includes("simulate enroll returned"),
  );
  const classified = classifyProviderError(combined, hasProviderSignal);
  const category = classified.category;
  let retryHint = classified.retryHint;
  if (!retryHint && combined.includes("contact support")) {
    retryHint = "contact_provider_support";
  }

  return {
    provider,
    providerLabel: providerLabel(provider),
    code,
    category,
    retryHint,
    summary,
    isProviderError: Boolean(provider || code || category),
  };
}

// retryHintGuidance maps a parsed retry hint to the English "next step" line that
// is appended to the provider-error details block.
function retryHintGuidance(retryHint?: string): string {
  switch (retryHint) {
    case "retry_after_provider_cooldown":
      return tr("ui.providerErrors.nextStepWaitForThe");
    case "free_provider_resources":
      return tr("ui.providerErrors.nextStepCheckLimitsQuota");
    case "contact_provider_support":
      return tr("ui.providerErrors.nextStepCheckTheProvider");
    default:
      return tr("ui.providerErrors.nextStepCheckTheLifecycle");
  }
}

export function buildManagedRuntimeProviderErrorDetails(
  errorMessage: string,
  backendDetails?: string,
): string {
  const info = parseManagedRuntimeProviderError(
    `${errorMessage}
${backendDetails ?? ""}`,
  );
  if (!info.isProviderError) return "";

  const lines = [tr("ui.providerErrors.theCloudProviderRejectedServer")];
  if (info.providerLabel)
    lines.push(
      tr("ui.providerErrors.provider", { provider: info.providerLabel }),
    );
  if (info.code)
    lines.push(tr("ui.providerErrors.errorCode", { code: info.code }));
  if (info.summary)
    lines.push(
      tr("ui.providerErrors.providerMessage", { summary: info.summary }),
    );

  lines.push(retryHintGuidance(info.retryHint));

  lines.push("");
  lines.push(tr("ui.providerErrors.technicalDetails"));
  lines.push(errorMessage);
  return lines.join("\n");
}

export function extractNestedProviderMessage(message: string): string {
  const start = message.indexOf("{");
  const end = message.lastIndexOf("}");
  if (start >= 0 && end > start) {
    try {
      const parsed = JSON.parse(message.slice(start, end + 1)) as {
        error?: { message?: unknown };
        message?: unknown;
      };
      const nested =
        typeof parsed.error?.message === "string"
          ? parsed.error.message
          : typeof parsed.message === "string"
            ? parsed.message
            : "";
      if (nested.trim()) return nested.trim();
    } catch {
      // fall through to plain text cleanup
    }
  }
  return message.trim();
}

export function stripProviderErrorPrefixes(message: string): string {
  let out = message.trim();
  let changed = true;
  while (changed) {
    changed = false;
    const before = out;
    out = out
      .replace(/^simulate enroll returned\s+\d+\s*:\s*/i, "")
      .replace(/^create\s+ionos-managed\s+node:\s*/i, "")
      .replace(/^create\s+centron-managed\s+node:\s*/i, "")
      .replace(/^create\s+gcp-managed\s+node:\s*/i, "")
      .replace(/^ionos create server request failed:\s*/i, "")
      .replace(/^centron create server request failed:\s*/i, "")
      .trim();
    changed = out !== before;
  }
  return out;
}

export function providerFromError(message: string): string {
  const lower = message.toLowerCase();
  if (lower.includes("ionos-managed") || lower.includes("ionos")) {
    return "ionos-managed";
  }
  if (lower.includes("centron-managed") || lower.includes("centron")) {
    return "centron-managed";
  }
  if (lower.includes("gcp-managed") || lower.includes("google cloud")) {
    return "gcp-managed";
  }
  return "";
}

export function providerLabel(provider?: string): string {
  switch (provider) {
    case "ionos-managed":
      return "IONOS";
    case "centron-managed":
      return "Centron";
    case "gcp-managed":
      return "Google Cloud";
    default:
      return provider || "";
  }
}

export function containsAny(value: string, needles: string[]): boolean {
  return needles.some((needle) => value.includes(needle));
}

/**
 * Ordered match rules for {@link getTroubleshootingForError}. The FIRST rule
 * whose `custom` predicate or `any` substring matches the error wins, so the
 * order here is significant and mirrors the original branch order. Encapsulating
 * the conditions as data keeps the lookup free of the deep if/complex-conditional
 * chain it used to carry.
 */
interface TroubleshootingRule {
  any: string[];
  entry: keyof typeof ERROR_TROUBLESHOOTING;
  custom?: (rawError: string) => boolean;
}

/**
 * The provider has not deleted a managed server yet and Homelab sends the
 * deletion again by itself. The words come from
 * providercontroljobs NativeDecommissionExhaustedError.
 */
export function isProviderDeletionPending(error: string): boolean {
  return error.toLowerCase().includes("sends the deletion again by itself");
}

/**
 * The backup is complete on the server and only its copy to the other location
 * failed: during the run (StackKits' reason code) or afterwards, while the
 * server went on copying (pkg/jobs remoteCopyOutcome). Whether and when a next
 * copy follows depends on the plan and on the cause, so the text does not say.
 */
export function isBackupCopyNotFinished(error: string): boolean {
  return containsAny(error.toLowerCase(), [
    "backup_offsite_copy_failed",
    "the remote copy failed on the server:",
  ]);
}

export const TROUBLESHOOTING_RULES: TroubleshootingRule[] = [
  { any: ["remote_ssh_homelab_unreachable"], entry: "homelab_unreachable" },
  {
    any: ["remote_ssh_auth_failed", "ssh: unable to authenticate"],
    entry: "ssh_rejected",
  },
  {
    any: ["remote_ssh_host_key_changed", "host key for"],
    entry: "ssh_host_key_changed",
  },
  { any: ["remote_ssh_sudo_refused"], entry: "ssh_sudo_refused" },
  { any: ["remote_ssh_not_ready"], entry: "ssh_not_reachable" },
  { any: [], custom: isProviderDeletionPending, entry: "provider_deletion_pending" },
  { any: [], custom: isBackupCopyNotFinished, entry: "backup_copy_not_finished" },
  // Teardown comes first because the headline has to be right about WHICH
  // operation failed before it can be right about why. Every later rule can
  // shadow a decommission error on an incidental substring - the provider rule
  // matches any text naming "ionos"/"centron" through its custom predicate,
  // which troubleshootingRuleMatches evaluates unconditionally, and the
  // network/conflict rules match on words a teardown error routinely carries.
  // The concrete provider text still reaches the operator through the panel
  // body, which renders the raw failure.
  {
    any: [
      "decommission",
      "decommissioning",
      "destroy request",
      "teardown",
      "custody is incomplete",
    ],
    entry: "managed_runtime_decommission_failed",
  },
  // The server did not run the step because it is still installing its own
  // update or first setup (pkg/jobs stackKitRuntimeConvergencePending). The
  // text of a rollout begins "StackKits rollout failed", so this comes
  // before the generic rollout rules. It stays behind the teardown rule: a
  // failed removal may have changed something.
  {
    any: [
      "stackkit_runtime_convergence_pending",
      "runtime convergence is pending",
      "command release does not match the locally verified release",
    ],
    entry: "server_getting_ready",
  },
  // Homelab itself was restarted meanwhile (pkg/orchestrator: the reclaimed
  // execution and the action that waited too long).
  {
    any: [
      "orphaned by process restart",
      "not started before homelab restarted",
      "interrupted when homelab restarted",
    ],
    entry: "homelab_restarted",
  },
  // The managed kombify.me certificate step failed on a server that is up and
  // connected. It must precede the generic rollout rules below: their needles
  // ("stackkit_rollout", "api error 429") also appear in this failure's text,
  // and their SSH/Docker advice does not apply to it.
  {
    any: [
      "typed_stackkit_origin_certificate_",
      "origin_certificate",
      "origin-certificate",
    ],
    entry: "stackkit_origin_certificate_failed",
  },
  // The node ended an apply that stopped reporting progress (the reason the
  // node writes is pkg/stackkitcommand ApplyStalledReason). Like the rule above
  // it must precede the generic rollout rules: the failure text always begins
  // "StackKits rollout failed".
  { any: ["stackkit_apply_stalled"], entry: "stackkit_apply_stalled" },
  // The apply used up its time while it still made progress, usually on a slow
  // line (pkg/jobs typedStackKitOperationError.TimedOut).
  {
    any: ["typed_stackkit_apply_timeout"],
    entry: "stackkit_apply_timeout",
    custom: (raw) =>
      /typed stackkits apply command \S+ failed: .*(deadline exceeded|timed out)/i.test(
        raw,
      ),
  },
  // Some parts are up and others are not (pkg/jobs errRolloutIncomplete). The
  // text goes on with StackKits' own "Architecture v2" words, so this precedes
  // the rule for a rejected v1 document.
  {
    any: ["so stackkits saved no apply result to verify"],
    entry: "stackkit_rollout_failed",
  },
  {
    get any() {
      return [
        tr("ui.providerErrors.kitDirectoryNotFound"),
        tr("ui.providerErrors.baseStackkitNotFound"),
      ];
    },
    entry: "stackkit_files_missing",
  },
  {
    get any() {
      return [
        "wizard_projection_rejected",
        "projection rejected",
        tr("ui.providerErrors.joiningASecondController"),
        tr("ui.providerErrors.thisNodeCouldNotBe2"),
      ];
    },
    entry: "wizard_projection_rejected",
  },
  // Specific StackSpec / contract validation failures must precede the generic
  // Architecture v2 and rollout rules so rollout-wrapped errors show the exact
  // plain-language cause instead of generic rollout or v1 guidance.
  {
    any: [
      "access.cloud-public-admin.exposure",
      "access.cloud-public-admin.ownerremoteoptin",
      "privileged_route_refused",
      "privileged_route_owner_decision_required",
    ],
    custom: (raw) =>
      /\baccess\.[a-z0-9-]+\.(exposure|ownerremoteoptin)\b/i.test(raw),
    entry: "invalid_stackspec_privileged_route",
  },
  {
    any: [
      "install.platform.setuppolicy.applicationdefault",
      "install.platform.management",
      "install.platform.providerref",
      "install.platform.fallbackallowed",
    ],
    custom: (raw) => /\b(?:spec\.)?install\.platform\.[a-z0-9._-]+/i.test(raw),
    entry: "invalid_stackspec_retired_platform",
  },
  {
    any: [
      "invalid_stackspec",
      "contract_conflict",
      "unrealized_capability",
      "refused_fields",
      "errinvalidplan",
      "specv2:",
    ],
    entry: "invalid_stackspec",
  },
  {
    get any() {
      return [
        "v1.unknown-fields",
        "migration_blockers",
        "architecture v2",
        "unsupported stackspec apiversion",
        tr("ui.providerErrors.v1StackspecCannotCarry"),
        tr("ui.providerErrors.joinRequiresAnArchitectureV2"),
        "canonical v2",
      ];
    },
    entry: "stackspec_v1_rejected",
  },
  {
    get any() {
      return [
        tr("ui.providerErrors.stackkitsArtifactGenerationFailed"),
        tr("ui.providerErrors.stackkitArtifactGenerationFailed"),
        tr("ui.providerErrors.stackkitsCliGenerateFailed"),
        tr("ui.providerErrors.stackkitCliGenerateFailed"),
        tr("ui.providerErrors.kombifyMeRegistrationFailed"),
        tr("ui.providerErrors.baseSubdomainLimitReached"),
        "api error 429",
        tr("ui.providerErrors.noSubdomainprefixIsConfigured"),
      ];
    },
    entry: "stackkit_artifact_generation",
  },
  {
    any: [
      "identity handoff",
      "owner login",
      "login gateway",
      "stackkit_outputs",
    ],
    entry: "stackkit_identity_handoff_missing",
  },
  {
    get any() {
      return [
        "stackkits rollout failed",
        "stackkit rollout failed",
        tr("ui.providerErrors.stackkitsCouldNotApply"),
        "stackkit_rollout",
        tr("ui.providerErrors.runtimeActionStackkitRollout"),
        "opentofu_apply_failed",
      ];
    },
    entry: "stackkit_rollout_failed",
  },
  { any: ["validation", "invalid"], entry: "validation_failed" },
  { any: ["network", "connection", "fetch"], entry: "network_error" },
  {
    any: ["no matching stackkit", "kit not found"],
    entry: "stackkit_not_found",
  },
  { any: ["database", "pocketbase"], entry: "database_error" },
  { any: ["unifier", "cue"], entry: "unifier_error" },
  {
    get any() {
      return [
        "lease enrollment failed",
        "create ionos-managed node",
        "create centron-managed node",
        "create gcp-managed node",
        "ionos create server",
        "centron create server",
        "storage creation",
        tr("ui.providerErrors.tooManyRecentCreateAnd"),
        "vdc-5-1091",
      ];
    },
    entry: "managed_runtime_provider_error",
    custom: (rawError) =>
      parseManagedRuntimeProviderError(rawError).isProviderError,
  },
  {
    get any() {
      return [
        "target_bootstrap",
        "target bootstrap",
        tr("ui.providerErrors.bootstrapManagedRuntimeTarget"),
        tr("ui.providerErrors.managedRuntimeTargetBootstrapFailed"),
        "remote command exited without exit status",
        tr("ui.providerErrors.withoutExitStatusOrExit"),
        "docker_ready=failed",
        "phase=docker_status status=failed",
      ];
    },
    entry: "managed_runtime_bootstrap_failed",
  },
  { any: ["conflict", "port"], entry: "service_conflict" },
  {
    any: [
      "managed runtime",
      "vm lease",
      "runtime_ssh_host",
      "runtime_public_ip",
    ],
    entry: "managed_runtime_pending",
  },
];

// troubleshootingRuleMatches reports whether a rule applies to the error: its
// custom predicate matches the raw error, or one of its substrings appears in
// the lower-cased error.
function troubleshootingRuleMatches(
  rule: TroubleshootingRule,
  rawError: string,
  lowerError: string,
): boolean {
  if (rule.custom?.(rawError) === true) return true;
  return rule.any.some((needle) => lowerError.includes(needle));
}

/**
 * Reports whether an error line exposes internal field paths or machine error
 * codes (for example `invalid_stackspec`, `access.cloud-public-admin.exposure`,
 * `install.platform.*`) that belong inside collapsed technical details rather
 * than primary owner-facing copy.
 */
const TECHNICAL_FAILURE_PATTERNS: readonly RegExp[] = [
  /\b(?:invalid_stackspec|privileged_route_[a-z_]+|contract_conflict|unrealized_capability|stackkit_[a-z_]+|typed_stackkit_[a-z_]+|remote_ssh_[a-z_]+|opentofu_[a-z_]+|backup_[a-z_]+|refused_fields|migration_blockers)\b/i,
  /\b(?:access\.[a-z0-9_-]+\.[a-z0-9_-]+|install\.platform\.[a-z0-9._-]+|install\.bootstrapLevel\b|(?:spec|resolvedPlan|stackkit_outputs)\.[a-z0-9_-]+(?:\.[a-z0-9_-]+)*)/i,
  /\bstackkit\/v\d/i,
  /\bstack-spec\.ya?ml\b/i,
  /\bspecv2:/i,
  /\b(?:error_code|reason_code)\s*[:=]/i,
  /\b[a-z]{3,}_[a-z]{3,}(?:_[a-z0-9]+)+\b/,
];

export function looksLikeTechnicalFailureText(text?: string): boolean {
  const trimmed = text?.trim();
  if (!trimmed) return false;
  return TECHNICAL_FAILURE_PATTERNS.some((pattern) => pattern.test(trimmed));
}

/**
 * Map error messages to troubleshooting categories
 */
export function getTroubleshootingForError(
  error: string,
): TroubleshootingEntry {
  const lowerError = error.toLowerCase();
  for (const rule of TROUBLESHOOTING_RULES) {
    if (troubleshootingRuleMatches(rule, error, lowerError)) {
      return ERROR_TROUBLESHOOTING[rule.entry];
    }
  }
  return ERROR_TROUBLESHOOTING.unknown_error;
}
