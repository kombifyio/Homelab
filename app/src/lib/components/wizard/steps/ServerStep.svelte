<!--
  ServerStep - wizard step 2 (Where should the server come from?).

  Embeddable module (ADR-0036 / D4c): a thin heading shell around the
  ServerRegistryPanel so the services dashboard and expansion runs can reuse
  the exact provisioning surface.
-->
<script lang="ts">
  import type { Snippet } from "svelte";
  import { SlidersHorizontal, ArrowRight, ShieldCheck } from "@lucide/svelte";
  import ServerRegistryPanel from "../ServerRegistryPanel.svelte";
  import ServerProvisioningStep from "../ServerProvisioningStep.svelte";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import WizardFieldError from "../WizardFieldError.svelte";
  import HomelabServerChoice from "../HomelabServerChoice.svelte";
  import ExistingAppTakeoverBanner from "../ExistingAppTakeoverBanner.svelte";
  import SmartHomeOrigin from "../creation-goal-card/SmartHomeOrigin.svelte";
  import {
    ORIGIN,
    smartHomeOrigin,
  } from "../creation-goal-card/smart-home-mail-setup.js";
  import { isSmartHomeApp } from "#lib/wizard/existing-apps.js";
  import { replaceSettings } from "#lib/wizard/setup-decisions.js";
  import CapacityHint from "../CapacityHint.svelte";
  import type {
    CapacityHint as CapacityHintModel,
    CapacitySize,
  } from "#lib/wizard/capacity-view.js";
  import ServerFitNotice, {
    type ServerFitTarget,
  } from "../ServerFitNotice.svelte";
  import type {
    DetectedExistingApp,
    ServerFitRecovery,
  } from "#lib/api/unifier.js";
  import type { WizardPreviewState } from "#lib/wizard/WizardPreviewController.js";
  import type { HomelabServerSelection } from "#lib/creation/homelab-servers.js";
  import type { ManagedProviderID, StackConfig } from "#lib/wizard/index.js";
  import { tr } from "#lib/i18n.svelte.js";
  import "../substep-rail.css";

  interface Props {
    config: StackConfig;
    nodeOptions?: Snippet<[StackConfig]>;
    nodeAlternative?: Snippet;
    showRole?: boolean;
    showServices?: boolean;
    lockFoundation?: boolean;
    joinSurface?: boolean;
    onmanagedproviderselect?: (provider: ManagedProviderID) => void;
    recommendedStackKit?: string;
    reviewMode?: boolean;
    selectionReady?: boolean;
    /** Reports the readiness of the selection to a frame that does not bind it. */
    onselectionchange?: (ready: boolean) => void;
    /** Reports an explicit user provisioning choice to the owning frame. */
    onuseredit?: () => void;
    /** Main wizard step number, the prefix of the sub-step rail (2.1, 2.2). */
    stepNumber?: number;
    /** The person's existing servers, offered before a new one. */
    homelab?: HomelabServerSelection;
    /** Selects the Cloud VPS edge server (`cloud-edge`) when founding `modern-homelab`. */
    onModernCloudServerSelect?: (serverId: string) => void;
    /** The modern_homelab_founding flag: Modern Homelab is offered only while it is on. */
    modernFounding?: boolean;
    /** Whether the selected use cases fit this server (advice, never a gate). */
    capacityHint?: CapacityHintModel;
    onCapacitySize?: (size: CapacitySize) => void;
    onCapacityOmit?: (goal: string) => void;
    storageHeld?: boolean;
    fitEnabled?: boolean;
    recommendationState?: WizardPreviewState;
    detectedExistingApps?: DetectedExistingApp[];
    smartHomeExistingConflict?: boolean;
    onAdoptExistingApp?: (app: DetectedExistingApp) => void;
    onOverrideExistingApp?: (app: DetectedExistingApp) => void;
    onFitRecovery?: (recovery: ServerFitRecovery) => void;
    onFitRecheck?: () => void;
  }

  let {
    config = $bindable(),
    nodeOptions,
    nodeAlternative,
    showRole = false,
    showServices = false,
    lockFoundation = false,
    joinSurface = false,
    onmanagedproviderselect,
    recommendedStackKit,
    reviewMode = false,
    selectionReady = $bindable(true),
    onselectionchange,
    onuseredit,
    stepNumber = 2,
    homelab,
    onModernCloudServerSelect,
    modernFounding = false,
    capacityHint,
    onCapacitySize,
    onCapacityOmit,
    storageHeld = false,
    fitEnabled = false,
    recommendationState,
    detectedExistingApps = [],
    smartHomeExistingConflict = false,
    onAdoptExistingApp,
    onOverrideExistingApp,
    onFitRecovery,
    onFitRecheck,
  }: Props = $props();
  const resolvedServerFit = $derived(
    recommendationState?.phase === "resolved"
      ? recommendationState.result.server_fit
      : undefined,
  );
  const fitTarget = $derived.by<ServerFitTarget | undefined>(() => {
    if (homelab?.loading || homelab?.selectionRequired) return undefined;
    if (homelab?.selected) return { server_id: homelab.selected };
    const mode = config.serverProvisioning.mode;
    if (mode === "kombify-cloud") {
      return {
        provider_id: config.providerId,
        offering_id: config.runtimeOfferingId,
      };
    }
    if (mode === "hypervisor") {
      return {
        source: "substrate",
        host: config.serverProvisioning.substrate?.serverId,
      };
    }
    if (mode === "connect-remote") {
      return {
        source: "ssh",
        host: config.serverProvisioning.remote.host.trim(),
      };
    }
    return { source: "install-command" };
  });
  // A chosen existing server is a complete answer; nothing new is set up.
  const homeField = useWizardField("server-home");
  const cloudField = useWizardField("server-cloud");
  const homeAssistantField = useWizardField("server-home-assistant");
  const existingChosen = $derived(Boolean(homelab?.selected));
  const selectionRequired = $derived(Boolean(homelab?.selectionRequired));
  // A package must be selected and checked before any fit advice can
  // describe the server. An incompatible previous size is not a target.
  const showCapacity = $derived(
    config.serverProvisioning.mode !== "kombify-cloud" || selectionReady,
  );
  const isModernFound = $derived(
    modernFounding &&
      !joinSurface &&
      !lockFoundation &&
      (config.serverProvisioning.stackkitFoundation === "modern-homelab" ||
        config.kit === "modern-homelab"),
  );
  const modernCloudCandidates = $derived(
    (homelab?.servers ?? []).filter(
      (server) =>
        server.state === "ready" &&
        !server.deploymentId &&
        server.environmentClass === "cloud" &&
        server.id !== homelab?.selected,
    ),
  );
  const homelabShown = $derived(
    Boolean(
      homelab &&
      (homelab.loading ||
        homelab.failed ||
        homelab.servers.length > 0 ||
        Boolean(homelab.notice) ||
        selectionRequired),
    ),
  );
  $effect(() =>
    onselectionchange?.(
      !homelab?.loading &&
        !selectionRequired &&
        (existingChosen || selectionReady),
    ),
  );

  // An unfinished search is no "none": the answer given before this server was
  // chosen can be changed right here. A found one is asked about above. Keep
  // the question mounted while the same server re-resolves after an answer so
  // keyboard focus stays on the radio group.
  const smartHomeSettings = $derived(config.useCaseSettings?.["smart-home"]);
  const smartHomeWantsHomeAssistant = $derived(
    Boolean(
      config.goals?.["smart-home"] && smartHomeSettings?.backend !== "openhab",
    ),
  );
  let resolvedServer = $state<string>();
  $effect(() => {
    if (recommendationState?.phase === "resolved") {
      resolvedServer = homelab?.selected;
    } else if (!existingChosen || homelab?.selected !== resolvedServer) {
      resolvedServer = undefined;
    }
  });
  const homeAssistantUnknown = $derived.by(() => {
    if (
      !existingChosen ||
      !config.goals?.["smart-home"] ||
      smartHomeSettings?.backend === "openhab"
    )
      return false;
    const result =
      recommendationState?.phase === "resolved"
        ? recommendationState.result
        : recommendationState?.phase === "loading" &&
            resolvedServer === homelab?.selected
          ? recommendationState.previous
          : undefined;
    const search = result?.existing_app_search;
    return (
      search !== undefined &&
      search !== "complete" &&
      !detectedExistingApps.some(isSmartHomeApp)
    );
  });
  function answerSmartHomeOrigin(origin: "new" | "existing" | undefined) {
    const { [ORIGIN]: _previous, ...rest } = smartHomeSettings ?? {};
    replaceSettings(
      config,
      "smart-home",
      origin ? { ...rest, [ORIGIN]: origin } : rest,
    );
    onuseredit?.();
  }
  let advancedOpen = $state(false);
  let detailsVisible = $state(false);
  // The provisioning module is a size container, and size containment scopes
  // CSS counters, so the advanced regions cannot continue its count on their
  // own; they start after the sub-steps shown above them.
  const substepsBeforeAdvanced = $derived(
    (homelabShown ? 1 : 0) + (nodeAlternative ? 0 : detailsVisible ? 2 : 1),
  );
</script>

<div
  class="substep-flow space-y-8"
  style:--substep-prefix={`"${stepNumber}."`}
  data-testid="easy-step-2"
>
  <div class="node-heading">
    <p class="eyebrow">{tr("wizard.server.eyebrow")}</p>
    <h2>
      {tr("wizard.server.title")}
    </h2>
    <p class="intro">
      {tr("wizard.server.subtitle")}
    </p>
  </div>

  {#if joinSurface}
    <div
      class="inheritance-context"
      role="note"
      data-testid="node-inherits-homelab"
    >
      <ShieldCheck size={19} strokeWidth={1.7} aria-hidden="true" />
      <div>
        <strong>{tr("wizard.server.join.title")}</strong>
        <p>{tr("wizard.server.join.description")}</p>
      </div>
    </div>
  {/if}

  {#if homelab && homelabShown}
    <HomelabServerChoice {homelab} />
  {:else}
    <WizardFieldError field={homeField} />
  {/if}

  {#if existingChosen && isModernFound}
    <section
      class="space-y-3 rounded-lg border border-border bg-card/70 p-4"
      data-testid="modern-cloud-edge-selector"
      aria-describedby={cloudField.describedBy()}
    >
      <div>
        <h3 class="text-base font-semibold text-foreground">
          {tr("wizard.server.modern.cloudEdgeTitle")}
        </h3>
        <p class="text-sm text-muted-foreground">
          {tr("wizard.server.modern.cloudEdgeDescription")}
        </p>
      </div>
      <WizardFieldError field={cloudField} />
      {#if modernCloudCandidates.length === 0}
        <p class="text-sm text-muted-foreground" role="note">
          {tr("wizard.server.modern.noCloudServerAvailable")}
        </p>
      {:else}
        <div class="grid gap-2 md:grid-cols-2">
          {#each modernCloudCandidates as server (server.id)}
            {@const chosen =
              server.publicAddressReady === true &&
              config.serverProvisioning.modernCloudServerId === server.id}
            <!-- A server without a public address is never shown as chosen. -->
            <button
              type="button"
              class="rounded-lg border border-border bg-background/80 p-3 text-start transition-colors hover:border-primary/60 disabled:cursor-not-allowed disabled:opacity-60 disabled:hover:border-border {chosen
                ? 'border-primary bg-primary/5 ring-1 ring-primary/20'
                : ''}"
              disabled={!server.publicAddressReady}
              aria-pressed={chosen}
              data-testid={`modern-cloud-server-${server.id}`}
              onclick={() => {
                if (onModernCloudServerSelect) {
                  onModernCloudServerSelect(server.id);
                } else {
                  config.serverProvisioning.modernCloudServerId = server.id;
                  onuseredit?.();
                }
              }}
            >
              <span class="block font-medium text-foreground"
                >{server.name}</span
              >
              <span class="block text-xs text-muted-foreground"
                >{server.id}</span
              >
              {#if !server.publicAddressReady}
                <span class="block text-xs text-muted-foreground">
                  {tr("wizard.server.modern.noPublicAddress", {
                    server: server.name,
                  })}
                </span>
              {/if}
            </button>
          {/each}
        </div>
      {/if}
    </section>
  {/if}

  {#if existingChosen && detectedExistingApps.length > 0}
    <div
      class="space-y-2"
      aria-describedby={homeAssistantField.describedBy()}
    >
      <ExistingAppTakeoverBanner
        apps={detectedExistingApps}
        smartHomeOrigin={smartHomeExistingConflict
          ? undefined
          : smartHomeSettings?.[ORIGIN]}
        onAdopt={smartHomeWantsHomeAssistant ? onAdoptExistingApp : undefined}
        onOverride={smartHomeWantsHomeAssistant
          ? onOverrideExistingApp
          : undefined}
      />
      <WizardFieldError field={homeAssistantField} />
    </div>
  {/if}
  {#if homeAssistantUnknown}
    <section class="space-y-3" data-testid="server-home-assistant-unknown">
      <p class="text-sm text-foreground" role="status">
        {tr("wizard.goals.smartHome.serverUnknown")}
      </p>
      <SmartHomeOrigin
        origin={smartHomeOrigin(smartHomeSettings)}
        onanswer={answerSmartHomeOrigin}
      />
    </section>
  {/if}

  <!-- While the person's servers are read or an explicit target requires a
       new choice, nothing for a new server is offered yet. -->
  {#if !existingChosen && !homelab?.loading && !selectionRequired}
    {#if !nodeAlternative}
      <ServerProvisioningStep
        bind:config
        bind:selectionReady
        bind:detailsVisible
        {onmanagedproviderselect}
        {onuseredit}
        {reviewMode}
        {joinSurface}
        substepOffset={homelabShown ? 1 : 0}
        {storageHeld}
        serverFit={resolvedServerFit}
      />
    {/if}

    <!-- The rating below says more about a server nobody could check. -->
    {#if !storageHeld && showCapacity && capacityHint && !(fitEnabled && capacityHint.status === "unknown")}
      <CapacityHint
        hint={capacityHint}
        onsize={onCapacitySize}
        onomit={onCapacityOmit}
      />
    {/if}

    {#if !storageHeld && showCapacity && fitEnabled}
      <ServerFitNotice
        state={recommendationState}
        target={fitTarget}
        location={config.managedLocation}
        onrecovery={onFitRecovery}
        onrecheck={onFitRecheck}
      />
    {/if}

    <section class="advanced-region">
      <button
        type="button"
        class="advanced-trigger"
        aria-expanded={advancedOpen}
        aria-controls="node-advanced-options"
        onclick={() => (advancedOpen = !advancedOpen)}
      >
        <SlidersHorizontal size={15} aria-hidden="true" />{tr(
          "wizard.advanced.title",
        )}<ArrowRight size={15} class="rtl:rotate-180" aria-hidden="true" />
      </button>
      {#if advancedOpen}
        <div
          id="node-advanced-options"
          class="advanced-content"
          style:counter-reset={`substep ${substepsBeforeAdvanced}`}
        >
          {@render nodeOptions?.(config)}
          {#if nodeAlternative}
            {@render nodeAlternative()}
          {:else}
            <ServerRegistryPanel
              bind:config
              showProvisioning={false}
              flat
              {showRole}
              {showServices}
              {lockFoundation}
              {joinSurface}
              {onmanagedproviderselect}
              {recommendedStackKit}
              {modernFounding}
            />
          {/if}
        </div>
      {/if}
    </section>
  {/if}
  {#if !storageHeld && fitEnabled && existingChosen}
    <ServerFitNotice
      state={recommendationState}
      target={homelab?.selected ? { server_id: homelab.selected } : undefined}
      onrecovery={onFitRecovery}
      onrecheck={onFitRecheck}
    />
  {/if}
</div>

<style>
  .inheritance-context {
    display: flex;
    align-items: flex-start;
    gap: 12px;
    border-inline-start: 2px solid var(--primary);
    padding: 4px 0 4px 16px;
    color: var(--muted-foreground);
    font-size: 13px;
    line-height: 1.55;
  }
  .inheritance-context :global(svg) {
    flex: none;
    margin-top: 2px;
    color: var(--primary);
  }
  .inheritance-context strong {
    display: block;
    color: var(--foreground);
    font-weight: 600;
  }
  .advanced-region {
    border-top: 1px solid var(--border);
    padding-top: 18px;
  }
  .advanced-trigger {
    margin-inline-start: var(--substep-rail);
    display: flex;
    gap: 9px;
    align-items: center;
    color: var(--muted-foreground);
    font-size: 12px;
    padding-block: 5px;
    cursor: pointer;
  }
  .advanced-trigger[aria-expanded="true"] {
    color: var(--primary);
  }
  .advanced-trigger[aria-expanded="true"] :global(svg:last-child) {
    transform: rotate(90deg);
  }
  .advanced-trigger:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
  .advanced-content {
    padding-top: 24px;
  }
  .node-heading {
    padding-block: 14px 10px;
  }
  .eyebrow {
    font-size: 10px;
    font-weight: 650;
    text-transform: uppercase;
    letter-spacing: 0.12em;
    color: var(--primary);
    margin-bottom: 9px;
  }
  h2 {
    font-size: clamp(27px, 3vw, 36px);
    font-weight: 600;
    letter-spacing: -0.035em;
    line-height: 1.15;
    text-wrap: balance;
  }
  .intro {
    max-width: 65ch;
    font-size: 14px;
    line-height: 1.75;
    color: var(--muted-foreground);
    margin-top: 14px;
  }
</style>
