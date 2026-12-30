import { tick, untrack } from "svelte";
import type { CreationContext } from "#lib/creation/context.js";
import { shouldDowngradeManagedRuntimeSelection } from "#lib/wizard/managed-runtime-selection.js";
import { revealWizardDetails } from "#lib/wizard/reveal-details.js";
import {
  applyServerProvisioningMode,
  getServerProvisioningModeChoices,
  normalizeIonosDatacenter,
  type ManagedProviderID,
  type StackConfig,
} from "#lib/wizard/index.js";
import { ManagedAvailabilityState } from "./managed-availability.svelte.js";
import {
  getChoicesForBranch,
  resolveRuntimeMode,
  type OwnEntryMode,
  type OwnSystemKind,
  type ProvisioningBranch,
  type ProvisioningChoice,
} from "./provisioning-helpers.js";

export interface ServerProvisioningControllerOptions {
  readonly creation: CreationContext;
  readonly getConfig: () => StackConfig;
  readonly getOnManagedProviderSelect: () =>
    | ((provider: ManagedProviderID) => void)
    | undefined;
  readonly getOnUserEdit: () => (() => void) | undefined;
  readonly onSyncOutputs: (
    selectionReady: boolean,
    detailsVisible: boolean,
  ) => void;
}

export class ServerProvisioningController {
  readonly #creation: CreationContext;
  readonly #getConfig: () => StackConfig;
  readonly #getOnManagedProviderSelect: () =>
    | ((provider: ManagedProviderID) => void)
    | undefined;
  readonly #getOnUserEdit: () => (() => void) | undefined;
  readonly #onSyncOutputs: (
    selectionReady: boolean,
    detailsVisible: boolean,
  ) => void;
  readonly #provisioningModes = getServerProvisioningModeChoices();

  #selectionRevision = 0;
  #notifiedManagedProvider: ManagedProviderID | null = null;

  readonly availability: ManagedAvailabilityState;

  ownEntry = $state<OwnEntryMode>("install-command");
  ownSystem = $state<OwnSystemKind>("ubuntu");
  branch = $state<ProvisioningBranch>("owned");
  shopping = $state(false);
  offeringReady = $state(false);
  systemDetailsOpen = $state(false);
  detailHeading = $state<HTMLElement | undefined>(undefined);

  constructor(options: ServerProvisioningControllerOptions) {
    this.#creation = options.creation;
    this.#getConfig = options.getConfig;
    this.#getOnManagedProviderSelect = options.getOnManagedProviderSelect;
    this.#getOnUserEdit = options.getOnUserEdit;
    this.#onSyncOutputs = options.onSyncOutputs;

    this.availability = new ManagedAvailabilityState({
      creation: options.creation,
      getConfig: options.getConfig,
    });

    this.ownEntry = untrack(() =>
      this.#getConfig().serverProvisioning.mode === "connect-remote"
        ? "connect-remote"
        : "install-command",
    );
    this.ownSystem = untrack(() =>
      this.#getConfig().serverProvisioning.mode === "hypervisor"
        ? "proxmox"
        : "ubuntu",
    );
    this.branch = untrack(() =>
      this.#getConfig().serverProvisioning.mode === "kombify-cloud" ||
      this.availability.managedReturnPending
        ? "new"
        : "owned",
    );
    this.systemDetailsOpen = untrack(
      () => this.#getConfig().serverProvisioning.mode === "hypervisor",
    );

    $effect(() => {
      if (
        !this.availability.managedReturnPending ||
        !this.availability.managedRuntimeSelectable ||
        this.availability.managedAllowance !== "included"
      ) {
        return;
      }
      untrack(() => {
        this.branch = "new";
        this.availability.endReturn();
        void this.selectMode("kombify-cloud", false);
      });
    });

    $effect(() => {
      const config = this.#getConfig();
      const {
        allowanceProvider,
        allowanceOffering,
        managedRuntimeSelectable,
        managedPlan,
        planNeeded,
        managedReturnPending,
        featuresReady,
        featuresLoading,
        allowancePending,
        verificationFailed,
        visibleManagedProviders,
      } = this.availability;

      const nextSelectionReady =
        this.showPathDetails &&
        (this.branch !== "new" ||
          (managedRuntimeSelectable &&
            this.offeringReady &&
            (!allowanceProvider ||
              (allowanceProvider === config.providerId &&
                allowanceOffering === config.runtimeOfferingId))));
      const nextDetailsVisible = this.shopping || this.showPathDetails;
      this.#onSyncOutputs(nextSelectionReady, nextDetailsVisible);

      // Never silently fall back to the terminal install command on SaaS or
      // during a managed checkout return: the inline plan offer and explicit
      // own-device button own that choice (platform-8f0n2.39, D-2026-11-10-02).
      if (
        config.serverProvisioning.mode === "kombify-cloud" &&
        managedPlan === undefined &&
        !planNeeded &&
        !managedReturnPending &&
        shouldDowngradeManagedRuntimeSelection({
          authenticated: this.#creation.auth.isAuthenticated,
          featuresReady,
          featuresLoading: featuresLoading || allowancePending,
          verificationFailed,
          selectable: managedRuntimeSelectable,
        })
      ) {
        applyServerProvisioningMode(config, "install-command");
      }

      if (
        config.serverProvisioning.mode === "kombify-cloud" &&
        managedRuntimeSelectable
      ) {
        if (
          !visibleManagedProviders.some(
            (item) => item.value === config.providerId,
          )
        ) {
          const firstProvider = visibleManagedProviders[0];
          if (firstProvider) {
            this.selectManagedProvider(firstProvider.value, false);
          }
        } else if (this.#notifiedManagedProvider !== config.providerId) {
          this.#notifiedManagedProvider = config.providerId;
          this.#getOnManagedProviderSelect()?.(config.providerId);
        }
      }
    });
  }

  readonly selectedEntry = $derived.by(() =>
    this.#getConfig().serverProvisioning.mode === "hypervisor"
      ? this.ownEntry
      : this.#getConfig().serverProvisioning.mode,
  );

  // Keep the choices reachable during rechecks and on a failed lookup.
  // Only the verified, explicitly selected package can advance the wizard.
  readonly showPathDetails = $derived.by(
    () =>
      !this.shopping &&
      (this.branch === "new"
        ? this.selectedEntry === "kombify-cloud" &&
          this.availability.visibleManagedProviders.length > 0 &&
          !this.availability.planNeeded
        : this.selectedEntry !== "kombify-cloud"),
  );

  readonly choices: readonly ProvisioningChoice[] = $derived.by(() =>
    getChoicesForBranch(this.branch, this.#provisioningModes),
  );

  mount(): void {
    this.availability.loadInitial();
  }

  async selectMode(mode: string, reveal = true): Promise<void> {
    if (mode === "kombify-cloud" && !this.availability.canEditManaged) {
      // A plan offer is a choice to review, never a provisioning allowance.
      if (this.availability.planNeeded) this.shopping = false;
      return;
    }
    if (mode !== "partner") {
      const config = this.#getConfig();
      const owned = mode === "install-command" || mode === "connect-remote";
      const runtimeMode = resolveRuntimeMode(mode, this.ownSystem);
      const changed =
        this.shopping ||
        this.selectedEntry !== mode ||
        config.serverProvisioning.mode !== runtimeMode;
      if (owned) this.ownEntry = mode;
      if (changed) {
        applyServerProvisioningMode(config, runtimeMode);
        this.systemDetailsOpen = runtimeMode === "hypervisor";
      }
    }
    this.shopping = mode === "partner";
    const revision = ++this.#selectionRevision;
    await tick();
    if (reveal && revision === this.#selectionRevision) {
      revealWizardDetails(this.detailHeading);
    }
  }

  chooseMode = (mode: string): void => {
    this.#getOnUserEdit()?.();
    this.availability.endReturn();
    void this.selectMode(mode);
  };

  selectBranch = (value: ProvisioningBranch): void => {
    if (this.branch === value) return;
    this.#getOnUserEdit()?.();
    this.availability.endReturn();
    this.branch = value;
    if (value === "owned") void this.selectMode(this.ownEntry, false);
    else void this.selectMode("kombify-cloud", false);
  };

  selectSystem = (system: OwnSystemKind): void => {
    this.#getOnUserEdit()?.();
    this.ownSystem = system;
    applyServerProvisioningMode(
      this.#getConfig(),
      system === "proxmox" ? "hypervisor" : this.ownEntry,
    );
  };

  selectManagedProvider = (
    provider: ManagedProviderID,
    userInitiated = true,
  ): void => {
    if (
      !this.availability.visibleManagedProviders.some(
        (item) => item.value === provider,
      )
    ) {
      return;
    }
    const config = this.#getConfig();
    if (userInitiated) {
      this.#getOnUserEdit()?.();
      config.providerChosen = true;
    }
    config.providerId = provider;
    this.#notifiedManagedProvider = provider;
    this.#getOnManagedProviderSelect()?.(provider);
    if (provider === "ionos") {
      config.ionosDatacenter = normalizeIonosDatacenter(config.ionosDatacenter);
    }
  };

  toggleSystemDetails = (): void => {
    this.systemDetailsOpen = !this.systemDetailsOpen;
  };
}
