import type { ManagedServerAllowance } from "#lib/api/stacks.js";
import type { CreationContext } from "#lib/creation/context.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import { NODE_GUIDES } from "#lib/docs-links.js";
import { managedProviders } from "#lib/wizard/managed-providers.js";
import type { ServerProvisioningMode } from "#lib/wizard/index.js";

export type ProvisioningBranch = "owned" | "new";
export type OwnEntryMode = "install-command" | "connect-remote";
export type OwnSystemKind = "ubuntu" | "proxmox";
export type ManagedProviderOption = (typeof managedProviders)[number];

export interface ProvisioningChoice {
  readonly value: string;
  readonly titleKey: MessageKey;
  readonly descriptionKey: MessageKey;
  readonly testId: string;
}

export interface ManagedFeatureDescriptor {
  readonly key: string;
  readonly label: string;
}

export interface ManagedAvailabilityCopyInput {
  readonly managedAllowance: ManagedServerAllowance | "pending";
  readonly featuresReady: boolean;
  readonly featuresLoading: boolean;
  readonly allowancePending: boolean;
  readonly verificationFailed: boolean;
  readonly planNeeded: boolean;
  readonly featuresErrorKind: ReturnType<
    CreationContext["features"]["errorKind"]["subscribe"]
  > extends never
    ? never
    : string | null;
  readonly missingBaseFeatures: readonly ManagedFeatureDescriptor[];
}

export const RETURN_RECHECK_DELAYS_MS = [3_000, 5_000, 8_000] as const;

export const SOURCE_TIPS: Record<string, { text: MessageKey; docs: string }> = {
  "install-command": {
    text: "wizard.tip.installCommand",
    docs: NODE_GUIDES.pairing,
  },
  "connect-remote": {
    text: "wizard.tip.connectRemote",
    docs: NODE_GUIDES.sshHost,
  },
  "kombify-cloud": { text: "wizard.tip.managed", docs: NODE_GUIDES.managed },
  partner: { text: "wizard.tip.partner", docs: NODE_GUIDES.sources },
};

export const PARTNER_CHOICE: ProvisioningChoice = {
  value: "partner",
  titleKey: "wizard.server.partner.title",
  descriptionKey: "wizard.server.partner.description",
  testId: "server-mode-partner",
};

export const PARTNER_PROVIDERS: readonly ManagedProviderOption[] =
  managedProviders.filter((item) => item.partner);

export function getChoicesForBranch(
  branch: ProvisioningBranch,
  modes: readonly ProvisioningChoice[],
): ProvisioningChoice[] {
  return branch === "owned"
    ? modes.filter((mode) => mode.value !== "kombify-cloud")
    : [
        ...modes.filter((mode) => mode.value === "kombify-cloud"),
        PARTNER_CHOICE,
      ];
}

export function getMissingBaseFeatures(
  allFeatures: ReadonlyMap<string, { enabled?: boolean }>,
): ManagedFeatureDescriptor[] {
  return [
    { key: "monthly_runtime", label: tr("ui.stacksId.monthlyRuntime") },
    {
      key: "monthly_runtime_cloudkit",
      label: tr("ui.serverProvisioningStep.cloudKitRollout"),
    },
  ].filter((feature) => allFeatures.get(feature.key)?.enabled !== true);
}

export function formatManagedSummary(
  input: Pick<
    ManagedAvailabilityCopyInput,
    | "managedAllowance"
    | "verificationFailed"
    | "featuresReady"
    | "featuresLoading"
    | "allowancePending"
    | "planNeeded"
  >,
): string {
  if (input.managedAllowance === "tier_required") {
    return tr("wizard.server.fit.reason.entitlement");
  }
  if (input.verificationFailed) {
    return tr("wizard.server.managed.verificationFailedCaption");
  }
  if (!input.featuresReady || input.featuresLoading || input.allowancePending) {
    return tr("wizard.server.managed.checking");
  }
  if (input.planNeeded) {
    return tr("wizard.server.managed.planCaption");
  }
  return tr("wizard.server.managed.unavailable");
}

export function formatManagedUnavailableReason(
  input: ManagedAvailabilityCopyInput,
): string {
  if (input.managedAllowance === "tier_required") {
    return tr("wizard.server.managed.entitlementRequiredNote");
  }
  if (input.featuresErrorKind === "auth") {
    return tr("wizard.server.managed.authFailed");
  }
  if (input.verificationFailed) {
    return tr("wizard.server.managed.verificationFailed");
  }
  if (!input.featuresReady || input.featuresLoading || input.allowancePending) {
    return tr("wizard.server.managed.checking");
  }
  if (input.missingBaseFeatures.length) {
    return tr("wizard.server.managed.baseMissing").replace(
      "{features}",
      input.missingBaseFeatures.map((feature) => feature.label).join(", "),
    );
  }
  return tr("wizard.server.managed.unavailable");
}

export function resolveDetailHeadingKey(selectedEntry: string): MessageKey {
  if (selectedEntry === "install-command") {
    return "wizard.server.next.command";
  }
  if (selectedEntry === "connect-remote") {
    return "wizard.server.next.remote";
  }
  return "wizard.server.next.managed";
}

export function resolveRuntimeMode(
  mode: string,
  ownSystem: OwnSystemKind,
): ServerProvisioningMode {
  const owned = mode === "install-command" || mode === "connect-remote";
  return (
    owned && ownSystem === "proxmox" ? "hypervisor" : mode
  ) as ServerProvisioningMode;
}
