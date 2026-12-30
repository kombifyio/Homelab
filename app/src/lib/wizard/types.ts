/**
 * kombify-Homelab Wizard Types
 *
 * Central type definitions for the wizard system.
 * The creation wizard produces a StackConfig as output.
 */

import {
  ACTIVE_STANDARD_BUNDLE,
  selectedCanonicalUseCasesFromGoals,
  CLOUD_STACKKIT_REF,
  USER_OWNED_STACKKIT_REF,
  cloneDefaultServerProvisioning,
  cloneStandardBundleDefaults,
  type CanonicalUseCaseGoalKey,
  type PlannedUseCaseGoalKey,
  type IonosDatacenterValue,
  type RegistryNodeRoleValue,
  type ServerProvisioningModeValue,
  type StackKitFoundationValue,
} from "./standardBundle";
import type { ManagedServerLocation } from "#lib/api/stacks.js";
import type { SubstrateAccelerator } from "#lib/api/substrates.js";
import type { HouseholdDraft } from "./household-draft";
import type { WizardIntent } from "#lib/api/wizardRuns.js";

/**
 * One use case's access decision while it is edited: a selected audience may
 * still have no person; the run request refuses that with a message.
 */
export interface UseCaseAccessChoice {
  mode: "inherit" | "local" | "remote-private";
  audience?: "owner" | "household" | "selected";
  person_refs?: string[];
}

/**
 * Where the owner manages the homelab day to day (D-2026-12-02-03): each
 * app's own UI, the self-hosted Homepage start page, or kombify Cloud.
 */
export type DashboardSurface = NonNullable<WizardIntent["dashboard_surface"]>;

/** The surface a lane starts with: Cloud where it exists, else the node's own start page. */
export function defaultDashboardSurface(
  lane: WizardDeploymentLane,
): DashboardSurface {
  return lane === "saas" ? "kombify-native" : "self-hosted-homepage";
}

/**
 * Home Assistant keeps its own dashboards whichever surface is chosen. Its
 * route is `smart-home.<domain>` (modules/home-assistant), for an own domain
 * and the local `lab.home` alike. kombify.me names stay one DNS level deep:
 * `<prefix>-smart-home.kombify.me` (ADR-0006 flat layout); a managed address,
 * the bare shared parent or a domain not chosen yet has no name until
 * kombify.me assigns one, so the address is unset.
 */
export function smartHomeAddress(
  domainBase: string | undefined,
  managed: boolean,
): string | undefined {
  const base = (domainBase ?? "").trim().toLowerCase().replace(/\.$/, "");
  if (!base || managed || base === "kombify.me") return undefined;
  if (base.endsWith(".kombify.me")) {
    const prefix = base.slice(0, -".kombify.me".length);
    return prefix.includes(".") ? undefined : `${prefix}-smart-home.kombify.me`;
  }
  return `smart-home.${base}`;
}

/** Setup depth of one workload (ADR-0055): clean, identity or tailored. */
export type WorkloadBootstrapLevel = NonNullable<
  WizardIntent["workload_bootstrap_levels"]
>[string];

/** The level a new stack starts with until the person overrides it. */
export const STACK_DEFAULT_BOOTSTRAP_LEVEL: WorkloadBootstrapLevel = "tailored";

/** Ordered shallow to deep, so a lower index is a downgrade. */
export const WORKLOAD_BOOTSTRAP_LEVELS: readonly WorkloadBootstrapLevel[] = [
  "clean",
  "identity",
  "tailored",
];

/**
 * Authentication method configuration
 */
export interface AuthConfig {
  allowUsernameLogin: boolean;
  allowEmailLogin: boolean;
  requirePassword: boolean;
  requireMfa: boolean;
  mfaMethod?: "totp" | "email";
  allowPasswordless: boolean;
  requireEmailVerification: boolean;
  centralIdentity: boolean;
  sessionTimeout: boolean;
}

/**
 * Owner bootstrap configuration for initial setup
 */
export type OwnerSource = "local" | "cloud" | "cloud-linked";
export type OwnerBootstrapMode = "auto" | "custom" | "none";
export type WizardDeploymentLane = "oss" | "self-hosted" | "saas";

export interface OwnerConfig {
  bootstrapMode: OwnerBootstrapMode;
  source: OwnerSource;
  username: string;
  email: string;
  displayName: string;
  recoveryPassphraseHash: string;
  recoveryMaterialRef: string;
}

/**
 * Network and access configuration
 */
export interface NetworkConfig {
  /** Canonical recorded publications, carried unchanged when reopening. */
  publications?: NonNullable<WizardIntent["access"]>["publications"];
  domainBase?: string;
  /** The e-mail address the home's own kombify.me address was confirmed with. */
  homeAddressEmail?: string;
  accessModeSelected?: boolean;
  accessMode: "home" | "anywhere";
  vpn: "headscale" | "wireguard" | "none";
  enableCloudflare: boolean;
  publicAccess: boolean;
  reverseProxy: boolean;
}

/**
 * Services to be deployed
 */
export interface ServicesConfig {
  pocketId: boolean;
  pocketbase: boolean;
  headscale: boolean;
  monitoring: boolean;
  traefik: boolean;
  vaultwarden: boolean;
  immich: boolean;
  files: boolean;
}

export type ServerMode =
  | "monthly-runtime"
  | "managed-cloud"
  | "user-owned"
  // Legacy persisted wizard sessions used this value for user-owned rollout
  // targets. New SaaS wizard output must use "user-owned".
  | "self-hosted";
export type ManagedProviderID = "centron" | "ionos" | "gcp";
export type RuntimeOfferingID =
  | "monthly-runtime-standard"
  | "monthly-runtime-premium"
  | "monthly-runtime-large";

/** Read an explicit catalog identity without changing the ordered resources. */
export function readRuntimeOfferingID(value: unknown): RuntimeOfferingID {
  switch (value) {
    case "monthly-runtime-standard":
    case "monthly-runtime-premium":
    case "monthly-runtime-large":
      return value;
    default:
      throw new Error("Unsupported managed runtime offering");
  }
}
export type IonosDatacenter = IonosDatacenterValue;
export type StackKitFoundation = StackKitFoundationValue;
export type RegistryNodeRole = RegistryNodeRoleValue;
export type ServerProvisioningMode = ServerProvisioningModeValue;
export type ServerConnectionMode =
  "managed-subscription" | "remote-ssh" | "agent-oneliner" | "substrate-guard";
export type RemoteServerAuthMethod = "ssh-key" | "password";

export function normalizeIonosDatacenter(
  datacenter: string | undefined,
): IonosDatacenter {
  const normalized = (datacenter || "")
    .trim()
    .toLowerCase()
    .replace(/\\/g, "/");
  switch (normalized) {
    case "de/fra":
    case "de-fra":
    case "fra":
    case "frankfurt":
      return "de/fra";
    case "de/txl":
    case "de-txl":
    case "txl":
    case "berlin":
      return "de/txl";
    case "us/ewr":
    case "us-ewr":
    case "ewr":
    case "newark":
      return "us/ewr";
    default:
      return "de/fra";
  }
}

interface ApplyServerProvisioningModeOptions {
  preserveExplicitProductKit?: boolean;
  preserveOwnerChoice?: boolean;
}

function applyManagedRuntimeStackKitDefault(config: StackConfig): void {
  if (
    !config.serverProvisioning.stackkitFoundation ||
    config.serverProvisioning.stackkitFoundation === USER_OWNED_STACKKIT_REF
  ) {
    config.serverProvisioning.stackkitFoundation = CLOUD_STACKKIT_REF;
  }
  if (!config.kit || config.kit === USER_OWNED_STACKKIT_REF) {
    config.kit = CLOUD_STACKKIT_REF;
  }
}

function applyUserOwnedStackKitDefault(
  config: StackConfig,
  options: ApplyServerProvisioningModeOptions = {},
): void {
  if (
    !config.serverProvisioning.stackkitFoundation ||
    (!options.preserveExplicitProductKit &&
      config.serverProvisioning.stackkitFoundation === CLOUD_STACKKIT_REF)
  ) {
    config.serverProvisioning.stackkitFoundation = USER_OWNED_STACKKIT_REF;
  }
  if (
    !config.kit ||
    (!options.preserveExplicitProductKit && config.kit === CLOUD_STACKKIT_REF)
  ) {
    config.kit = USER_OWNED_STACKKIT_REF;
  }
}

export interface RemoteServerConfig {
  host: string;
  sshPort: number;
  sshUser: string;
  authMethod: RemoteServerAuthMethod;
  sshKeyLabel: string;
  sshPassword: string;
  /**
   * Hosted Homelab: the kombify Wallet "server access" item that holds the
   * SSH credential. When set, no key label or password is sent.
   */
  sshWalletItemId?: string;
  useSudo: boolean;
}

export interface ServerProvisioningConfig {
  mode: ServerProvisioningMode;
  connectionMode: ServerConnectionMode;
  stackkitFoundation: StackKitFoundation;
  nodeRole: RegistryNodeRole;
  /** Bound Cloud VPS edge server id (`cloud-edge`) for founding `modern-homelab`. */
  modernCloudServerId?: string;
  remote: RemoteServerConfig;
  substrate?: SubstrateGuestConfig;
  /** The server Create connected first (connected-server.ts). */
  connectedServer?: { target: string; serverId: string };
}

/** Placement stays in Homelab; it never enters a StackKits ResolvedPlan. */
export interface SubstrateGuestConfig {
  advisoryInventory?: {
    cpu: number;
    memoryMiB: number;
    diskGiB: number;
    hasBridge: boolean;
  };
  appliance?: {
    profileId: "haos";
    storage: string;
    bridge: string;
    cpu: number;
    memoryMiB: number;
    diskGiB: number;
  };
  serverId: string;
  profileId: "ubuntu-26.04" | "ubuntu-24.04";
  storage: string;
  bridge: string;
  cpu: number;
  memoryMiB: number;
  diskGiB: number;
  /** Set from the catalog: a selected use case cannot run without a GPU. */
  requiresAccelerator?: boolean;
  /** The GPU the node proposed for this guest; filled in, never typed. */
  accelerator?: SubstrateAccelerator;
}

/** The same check drives admission and the field shown on a blocked attempt. */
export function invalidSubstrateGuestField(guest: SubstrateGuestConfig | undefined) {
  if (!guest?.serverId.trim()) return "serverId";
  if (!guest.storage.trim()) return "storage";
  if (!guest.bridge.trim()) return "bridge";
  if (guest.profileId !== "ubuntu-26.04" && guest.profileId !== "ubuntu-24.04")
    return "serverId";
  if (!Number.isInteger(guest.cpu) || guest.cpu < 2) return "cpu";
  if (!Number.isInteger(guest.memoryMiB) || guest.memoryMiB < 2048)
    return "memoryMiB";
  if (!Number.isInteger(guest.diskGiB) || guest.diskGiB < 32)
    return "diskGiB";
  if (guest.requiresAccelerator && !guest.accelerator?.address)
    return "accelerator";
  return undefined;
}

export function isValidSubstrateGuest(
  guest: SubstrateGuestConfig | undefined,
): boolean {
  return invalidSubstrateGuestField(guest) === undefined;
}

export function isManagedServerMode(mode: ServerMode): boolean {
  return mode === "monthly-runtime" || mode === "managed-cloud";
}

/**
 * Identity provider configuration
 */
export type IdentityProvider = "pocket-id" | "pocketbase";

export type IdentityBackendCapability =
  "external-identity" | "pocketbase" | "passkeys";

export interface IdentityConfig {
  toolProvider: IdentityProvider;
  homelabProvider: IdentityProvider;
  requiresPasskeys: boolean;
  backendCapability: IdentityBackendCapability;
}

/**
 * Advanced settings
 */
export interface AdvancedConfig {
  isolation: "isolated" | "shared";
  autostart: "auto" | "manual";
  backupsEnabled: boolean;
  autoUpdates: boolean;
  centralIdentity: boolean;
  rbac: boolean;
  sessionTimeout: string;
  sso: boolean;
}

/**
 * User audience configuration
 */
export interface AudienceConfig {
  onlyMe: boolean;
  familyFriends: boolean;
  public: boolean;
}

/**
 * Feature goals selected in easy wizard
 */
export type GoalsConfig = Record<CanonicalUseCaseGoalKey, boolean> & {
  everything: boolean;
} & Partial<Record<PlannedUseCaseGoalKey, boolean>>;

export function selectedUseCasesFromGoals(
  goals: Partial<GoalsConfig> | undefined,
): CanonicalUseCaseGoalKey[] {
  return selectedCanonicalUseCasesFromGoals(goals);
}

/**
 * Unified stack configuration - output of both wizards
 * This is the central data structure that gets passed to the initialization module
 */
export interface StackConfig {
  // Basic info
  name: string;
  provider: "local" | "cloud";
  wizardType: "easy";
  kit: StackKitFoundation;
  serverMode: ServerMode;
  runtimeOfferingId: RuntimeOfferingID;
  providerId: ManagedProviderID;
  /** The person picked this provider; without it the offering's default order decides. */
  providerChosen?: boolean;
  /** The chosen place of a managed server; without it the default one. */
  managedLocation?: ManagedServerLocation;
  ionosDatacenter: IonosDatacenter;
  verificationStatus: "pending" | "verified" | "failed";
  serverProvisioning: ServerProvisioningConfig;

  // Goals (easy mode) or direct service selection (techie mode)
  goals?: GoalsConfig;
  /**
   * The operator's decisions per selected use case, keyed by use-case slug
   * then setting id, holding only what was set explicitly. Defaults live in
   * the StackKits catalog and are never copied here, so a later release with
   * a different default does not carry a stale copy.
   */
  useCaseSettings?: Record<string, Record<string, string | boolean>>;
  /** Draft-only profile choices and goals introduced by each profile. */
  creationProfiles?: Partial<
    Record<
      import("./creationTemplates.js").CreationTemplateId,
      {
        added: import("./standardBundle.js").GoalConfigKey[];
        /**
         * The last catalog's list of possible wishes. A restored draft
         * reconciles it on load. The server verifies each new request.
         */
        allowedExpansion?: string[];
      }
    >
  >;
  /** Capability selections per use case: an option id or "off". Explicit only. */
  useCaseCapabilities?: Record<string, Record<string, string>>;
  /**
   * Desired guided-setup decisions in the existing draft, including pending
   * choices and explicit empty/off answers. Link handoffs prefill this same
   * draft. Executable selection is separate; these answers never execute.
   */
  useCaseSetupAnswers?: Record<string, Record<string, string[]>>;
  /**
   * Reach and people per use case, set only by a deliberate change. Absent:
   * the homelab default and any saved decision stay; `inherit` withdraws a
   * saved decision. Desired only: the backend saves it and blocks until the
   * node can enforce it.
   */
  useCaseAccess?: Record<string, UseCaseAccessChoice>;
  /**
   * Setup depth per use case, set only by a deliberate override. Absent: the
   * use case inherits the stack default.
   */
  workloadBootstrapLevels?: Record<string, WorkloadBootstrapLevel>;
  /**
   * The language and time zone the review showed for the home. Set when the
   * answers are handed on; absent for a home that has its own.
   */
  region?: import("./home-region.js").HomeRegion;
  services: ServicesConfig;

  // Access & Network
  platformServices?: Record<string, string>;
  network: NetworkConfig;
  /** Where the homelab is managed; the lane default until the person chooses. */
  dashboardSurface?: DashboardSurface;
  dashboardSurfaceSelected?: boolean;

  // Users & Audience
  audience: AudienceConfig;
  household?: HouseholdDraft;

  // Authentication
  identity: IdentityConfig;
  auth: AuthConfig;
  owner: OwnerConfig;
  // Advanced options
  advanced: AdvancedConfig;

  // Discovered nodes (from network discovery)
  discoveredNodes?: DiscoveredNodeConfig[];
}

/**
 * Discovered node configuration for wizard integration
 */
export interface DiscoveredNodeConfig {
  deviceId: string;
  ip: string;
  hostname?: string;
  mac?: string;
  role: "main" | "worker" | "storage";
  sshUser?: string;
  sshPort?: number;
  services?: string[];
  system?: {
    os?: string;
    distribution?: string;
    cpuCores?: number;
    memoryMb?: number;
    diskGb?: number;
    dockerStatus?: string;
  };
}

/**
 * Wizard step definition
 */
export interface WizardStep {
  id: number;
  key: string;
  label: string;
  labelKey?: string; // i18n key for future
}

/**
 * Easy wizard steps
 * NOTE: Requirements are shown AFTER stack creation on the /stacks/creating page,
 * not as part of the wizard. The Unifier runs post-wizard.
 */
export const EASY_STEPS: WizardStep[] = [
  ...ACTIVE_STANDARD_BUNDLE.wizard.steps.easy,
];

/**
 * Default stack configuration
 */
export function createDefaultConfig(
  lane: WizardDeploymentLane = "self-hosted",
): StackConfig {
  const config = cloneStandardBundleDefaults() as StackConfig;
  config.household = { profile: "solo", people: [] };
  return applyWizardDeploymentLane(config, lane);
}

export function createDefaultServerProvisioningConfig(): ServerProvisioningConfig {
  return cloneDefaultServerProvisioning() as ServerProvisioningConfig;
}

// Easy Wizard owns one passkey-first login path. Legacy drafts may still carry
// the former opt-out default, so normalize them through this central helper
// before rendering or submitting instead of letting the UI overstate intent.
export function applyPasskeyFirstOwnerLogin(config: StackConfig): void {
  delete (config as StackConfig & { admin?: unknown }).admin;
  if (config.owner.bootstrapMode === "none") return;
  config.identity.toolProvider = "pocket-id";
  config.identity.homelabProvider = "pocket-id";
  config.identity.requiresPasskeys = true;
  config.identity.backendCapability = "passkeys";
  config.auth.requirePassword = false;
  config.auth.requireMfa = false;
  config.auth.allowPasswordless = false;
}

export function applyServerProvisioningMode(
  config: StackConfig,
  mode: ServerProvisioningMode,
  options: ApplyServerProvisioningModeOptions = {},
): void {
  if (!config.serverProvisioning) {
    config.serverProvisioning = createDefaultServerProvisioningConfig();
  }
  config.serverProvisioning.stackkitFoundation ||=
    config.kit || USER_OWNED_STACKKIT_REF;
  config.serverProvisioning.nodeRole ||= "foundation";
  config.serverProvisioning.mode = mode;
  // Every server starts at the standard, "At home and on the go"; only the
  // person's own choice moves it to "At home, on my own Wi-Fi".
  if (!config.network.accessModeSelected && !options.preserveOwnerChoice) {
    config.network.accessMode = "anywhere";
  }
  switch (mode) {
    case "hypervisor":
      applyUserOwnedStackKitDefault(config, options);
      config.provider = "local";
      config.serverMode = "user-owned";
      config.serverProvisioning.connectionMode = "substrate-guard";
      config.serverProvisioning.substrate ??= {
        serverId: "",
        profileId: "ubuntu-26.04",
        storage: "",
        bridge: "",
        cpu: 2,
        memoryMiB: 4096,
        diskGiB: 64,
      };
      if (!options.preserveOwnerChoice)
        resetAutoCloudOwnerForUserOwnedMode(config);
      break;
    case "kombify-cloud":
      applyManagedRuntimeStackKitDefault(config);
      config.provider = "cloud";
      config.serverMode = "monthly-runtime";
      config.serverProvisioning.connectionMode = "managed-subscription";
      config.ionosDatacenter = normalizeIonosDatacenter(config.ionosDatacenter);
      if (!config.runtimeOfferingId) {
        config.runtimeOfferingId = "monthly-runtime-standard";
      }
      if (!options.preserveOwnerChoice) {
        config.owner.bootstrapMode = "auto";
        config.owner.source = "cloud";
        config.owner.username = "";
        config.owner.email = "";
        config.owner.displayName = "";
        config.owner.recoveryPassphraseHash = "";
        config.owner.recoveryMaterialRef ||=
          "homelab://recovery/stacks/homelab";
        config.identity.toolProvider = "pocket-id";
        config.identity.homelabProvider = "pocket-id";
        config.identity.requiresPasskeys = true;
        config.identity.backendCapability = "passkeys";
        config.auth.requirePassword = false;
        config.auth.requireMfa = false;
        config.auth.allowPasswordless = false;
      }
      break;
    case "connect-remote":
      applyUserOwnedStackKitDefault(config, options);
      config.provider = "local";
      config.serverMode = "user-owned";
      config.serverProvisioning.connectionMode = "remote-ssh";
      if (!options.preserveOwnerChoice)
        resetAutoCloudOwnerForUserOwnedMode(config);
      break;
    case "install-command":
      applyUserOwnedStackKitDefault(config, options);
      config.provider = "local";
      config.serverMode = "user-owned";
      config.serverProvisioning.connectionMode = "agent-oneliner";
      if (!options.preserveOwnerChoice)
        resetAutoCloudOwnerForUserOwnedMode(config);
      break;
  }
}

// resetAutoCloudOwnerForUserOwnedMode reverses the managed-lane owner defaults
// when the user leaves kombify-cloud provisioning: the SaaS auto "cloud" owner
// cannot seed a user-owned rollout, so the wizard falls back to a custom local
// owner. An explicit cloud-linked selection is preserved.
function resetAutoCloudOwnerForUserOwnedMode(config: StackConfig): void {
  if (config.owner.source !== "cloud") return;
  config.owner.bootstrapMode = "custom";
  config.owner.source = "local";
}

export function applyWizardDeploymentLane(
  config: StackConfig,
  lane: WizardDeploymentLane,
): StackConfig {
  // Standalone stays cloud-independent: only the hosted lane starts on Cloud.
  if (!config.dashboardSurfaceSelected) {
    config.dashboardSurface = defaultDashboardSurface(lane);
  }
  switch (lane) {
    case "saas":
      applyServerProvisioningMode(config, "kombify-cloud");
      config.owner.bootstrapMode = "auto";
      config.owner.source = "cloud";
      config.owner.username = "";
      config.owner.email = "";
      config.owner.displayName = "";
      config.owner.recoveryPassphraseHash = "";
      config.owner.recoveryMaterialRef ||=
        "homelab://recovery/stacks/homelab";
      config.identity.toolProvider = "pocket-id";
      config.identity.homelabProvider = "pocket-id";
      config.identity.requiresPasskeys = true;
      config.identity.backendCapability = "passkeys";
      config.auth.requirePassword = false;
      config.auth.requireMfa = false;
      config.auth.allowPasswordless = false;
      return config;
    case "oss":
    case "self-hosted":
      applyServerProvisioningMode(config, "install-command");
      config.owner.bootstrapMode ||= "custom";
      config.owner.source = "local";
      return config;
  }
}

export function normalizeServerProvisioningConfig(
  config: StackConfig,
): ServerProvisioningConfig {
  if (!config.serverProvisioning) {
    config.serverProvisioning = createDefaultServerProvisioningConfig();
  }
  config.serverProvisioning.stackkitFoundation ||=
    config.kit || USER_OWNED_STACKKIT_REF;
  config.serverProvisioning.nodeRole ||= "foundation";
  applyServerProvisioningMode(config, config.serverProvisioning.mode, {
    preserveExplicitProductKit: true,
    preserveOwnerChoice: true,
  });
  return config.serverProvisioning;
}

export function createDefaultIdentityConfig(): IdentityConfig {
  return cloneStandardBundleDefaults().identity as IdentityConfig;
}
