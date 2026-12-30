import { tr } from "#lib/i18n.svelte.js";
import { containsAny, parseManagedRuntimeProviderError } from "./classification.js";
import type { ERROR_TROUBLESHOOTING } from "./guide.js";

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
export function troubleshootingRuleMatches(
  rule: TroubleshootingRule,
  rawError: string,
  lowerError: string,
): boolean {
  if (rule.custom?.(rawError) === true) return true;
  return rule.any.some((needle) => lowerError.includes(needle));
}
