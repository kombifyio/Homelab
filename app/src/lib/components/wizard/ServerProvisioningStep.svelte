<script lang="ts">
  import { onMount } from "svelte";
  import { SlidersHorizontal } from "@lucide/svelte";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import WizardFieldError from "./WizardFieldError.svelte";
  import ManagedServerOptions from "./ManagedServerOptions.svelte";
  import SourceBranchSelector from "./server-provisioning/SourceBranchSelector.svelte";
  import SourceOptionCards from "./server-provisioning/SourceOptionCards.svelte";
  import ManagedAvailabilityNote from "./server-provisioning/ManagedAvailabilityNote.svelte";
  import PartnerWorkspaceSection from "./server-provisioning/PartnerWorkspaceSection.svelte";
  import OwnedServerDetails from "./server-provisioning/OwnedServerDetails.svelte";
  import { ServerProvisioningController } from "./server-provisioning/provisioning-controller.svelte.js";
  import { resolveDetailHeadingKey } from "./server-provisioning/provisioning-helpers.js";
  import type { ManagedProviderID, StackConfig } from "#lib/wizard/index.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { ServerFit } from "#lib/api/unifier.js";

  let {
    config = $bindable(),
    selectionReady = $bindable(true),
    detailsVisible = $bindable(false),
    onmanagedproviderselect,
    onuseredit,
    reviewMode = false,
    joinSurface = false,
    substepOffset = 0,
    storageHeld = false,
    serverFit,
  }: {
    config: StackConfig;
    selectionReady?: boolean;
    /** Whether the path details region (the second sub-step) is shown. */
    detailsVisible?: boolean;
    reviewMode?: boolean;
    joinSurface?: boolean;
    onmanagedproviderselect?: (provider: ManagedProviderID) => void;
    /** Reports an explicit user provisioning choice (buttons do not fire input/change). */
    onuseredit?: () => void;
    /**
     * Sub-steps shown before this module. It is a size container, which scopes
     * CSS counters, so it cannot continue the count of the step on its own.
     */
    substepOffset?: number;
    storageHeld?: boolean;
    serverFit?: ServerFit;
  } = $props();

  const creation = useCreationContext();
  const controller = new ServerProvisioningController({
    creation,
    getConfig: () => config,
    getOnManagedProviderSelect: () => onmanagedproviderselect,
    getOnUserEdit: () => onuseredit,
    onSyncOutputs: (nextSelectionReady, nextDetailsVisible) => {
      selectionReady = nextSelectionReady;
      detailsVisible = nextDetailsVisible;
    },
  });
  const availability = controller.availability;
  const source = useWizardField("server-selection");
  const needsSource = $derived(
    source.invalid && !controller.shopping && !controller.showPathDetails,
  );

  onMount(() => {
    controller.mount();
  });
</script>

<div
  class="node-sources"
  data-testid="server-provisioning-step"
  style:counter-reset={substepOffset ? `substep ${substepOffset}` : undefined}
>
  <div
    class="source-region"
    data-substep
    role="group"
    aria-label={tr("wizard.server.title")}
    aria-describedby={needsSource ? source.errorId : undefined}
  >
    <SourceBranchSelector
      branch={controller.branch}
      onSelectBranch={controller.selectBranch}
    />

    {#if needsSource}<WizardFieldError field={source} />{/if}

    <SourceOptionCards
      branch={controller.branch}
      choices={controller.choices}
      shopping={controller.shopping}
      selectedEntry={controller.selectedEntry}
      planNeeded={availability.planNeeded}
      managedRuntimeSelectable={availability.managedRuntimeSelectable}
      canEditManaged={availability.canEditManaged}
      managedReturnPending={availability.managedReturnPending}
      managedSummary={availability.managedSummary}
      onChooseMode={controller.chooseMode}
    />

    {#if controller.branch === "new" && !availability.managedRuntimeSelectable && !storageHeld}
      <ManagedAvailabilityNote
        planNeeded={availability.planNeeded}
        managedPlan={availability.managedPlan}
        managedUnavailableReason={availability.managedUnavailableReason}
        verificationFailed={availability.verificationFailed}
        featuresReady={availability.featuresReady}
        featuresLoading={availability.featuresLoading}
        allowancePending={availability.allowancePending}
        onRecheck={availability.recheck}
        onSelectOwned={() => controller.selectBranch("owned")}
      />
    {/if}
  </div>

  {#if controller.shopping}
    <PartnerWorkspaceSection
      bind:detailHeading={controller.detailHeading}
      onSelectOwned={() => controller.selectBranch("owned")}
    />
  {:else if controller.showPathDetails}
    <section
      class="path-details"
      aria-labelledby="node-path-heading"
      data-substep
    >
      <div class="detail-heading" bind:this={controller.detailHeading}>
        <h3 id="node-path-heading">
          {tr(resolveDetailHeadingKey(controller.selectedEntry))}
        </h3>
        {#if controller.selectedEntry !== "kombify-cloud"}
          <button
            type="button"
            class="system-trigger"
            aria-expanded={controller.systemDetailsOpen}
            aria-controls="node-system-settings"
            onclick={controller.toggleSystemDetails}
          >
            <SlidersHorizontal size={15} aria-hidden="true" />{tr(
              config.serverProvisioning.mode === "hypervisor"
                ? "wizard.server.system.proxmox"
                : "wizard.server.system.ubuntu",
            )}<span>{tr("wizard.server.choice.change")}</span>
          </button>
        {/if}
      </div>

      {#if controller.selectedEntry === "kombify-cloud"}
        <ManagedServerOptions
          bind:config
          bind:offeringReady={controller.offeringReady}
          allowanceVerified={!storageHeld && availability.managedRuntimeSelectable}
          tierRequired={availability.managedAllowance === "tier_required"}
          providers={availability.visibleManagedProviders}
          onselect={controller.selectManagedProvider}
          onedit={onuseredit}
          {serverFit}
        />
      {:else}
        <OwnedServerDetails
          bind:config
          selectedEntry={controller.selectedEntry}
          systemDetailsOpen={controller.systemDetailsOpen}
          {reviewMode}
          {joinSurface}
          deploymentId={creation.deploymentId}
          onSelectSystem={controller.selectSystem}
        />
      {/if}
    </section>
  {/if}
</div>

<style>
  .node-sources {
    container: node-sources / inline-size;
    min-width: 0;
  }
  .source-region {
    --substep-top: 17px;
  }
  .path-details {
    --substep-top: 26px;
    margin-top: 32px;
    padding-top: 28px;
    border-top: 1px solid var(--border);
  }
  .detail-heading {
    display: flex;
    flex-wrap: wrap;
    justify-content: space-between;
    align-items: center;
    gap: 14px 24px;
    scroll-margin-top: 110px;
    margin-bottom: 22px;
  }
  .detail-heading h3 {
    font-size: 20px;
    font-weight: 550;
    letter-spacing: -0.025em;
  }
  .system-trigger {
    display: inline-flex;
    align-items: center;
    gap: 9px;
    font-size: 12px;
    cursor: pointer;
    color: var(--muted-foreground);
    padding-block: 8px;
  }
  .system-trigger span {
    color: var(--primary);
    text-decoration: underline;
    text-underline-offset: 4px;
    margin-inline-start: 5px;
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 5px;
  }
  @media (prefers-reduced-motion: reduce) {
    button {
      transition: none;
    }
  }
</style>
