<script lang="ts">
  import { onDestroy, onMount, tick } from "svelte";
  import {
    ArrowUpRight,
    Check,
    Cpu,
    HardDrive,
    MemoryStick,
    MapPin,
  } from "@lucide/svelte";
  import BrandLogoScope from "../BrandLogoScope.svelte";
  import BrandLogoIcon from "../BrandLogoIcon.svelte";
  import {
    getMonthlyRuntimeOfferings,
    type MonthlyRuntimeOffering,
  } from "#lib/api/stacks.js";
  import type { ServerFit } from "#lib/api/unifier.js";
  import {
    readRuntimeOfferingID,
    type ManagedProviderID,
    type StackConfig,
  } from "#lib/wizard/index.js";
  import { managedLocationContinent, managedLocationPlace } from "#lib/wizard/managed-locations.js";
  import { managedProviderPlace, managedProviders } from "#lib/wizard/managed-providers.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import { NODE_GUIDES } from "#lib/docs-links.js";
  import InfoTip from "./InfoTip.svelte";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import ManagedCreationPauseNotice from "./ManagedCreationPauseNotice.svelte";
  import WizardFieldError from "./WizardFieldError.svelte";
  import { ManagedProviderChoice } from "#lib/creation/managed-provider-choice.svelte.js";
  import {
    isManagedCreationHeld,
    managedCreationPauses,
    managedCreationScope,
  } from "#lib/creation/creation-pause.svelte.js";

  let {
    config = $bindable(),
    offeringReady = $bindable(false),
    allowanceVerified,
    tierRequired,
    providers,
    onselect,
    onedit,
    serverFit,
  }: {
    config: StackConfig;
    offeringReady?: boolean;
    allowanceVerified: boolean;
    tierRequired: boolean;
    providers: ReadonlyArray<(typeof managedProviders)[number]>;
    onselect: (provider: ManagedProviderID, userInitiated?: boolean) => void;
    /** The person changed the order without choosing a provider. */
    onedit?: () => void;
    serverFit?: ServerFit;
  } = $props();
  const creation = useCreationContext();
  const source = useWizardField("server-selection");
  const providerField = useWizardField("managed-provider", "immediate");
  const offeringField = useWizardField("managed-offering", "immediate");
  const fitEnabled = $derived(
    creation.features.isEnabled("server_hardware_fit"),
  );
  let offerings = $state<MonthlyRuntimeOffering[]>([]);
  let loading = $state(true);
  let loadFailed = $state(false);
  const provider = $derived(
    providers.find((item) => item.value === config.providerId),
  );
  const availableOfferings = $derived(
    offerings.filter((item) =>
      config.providerId
        ? Boolean(item.provider_packages?.[config.providerId])
        : true,
    ),
  );
  const offering = $derived(
    availableOfferings.find((item) => item.id === config.runtimeOfferingId),
  );
  const unsupportedSelection = $derived(
    Boolean(config.providerId && !offering),
  );
  const selectedFit = $derived(
    serverFit?.provider_id === config.providerId &&
      serverFit?.offering_id === config.runtimeOfferingId
      ? serverFit
      : undefined,
  );
  const needsAllYouNeed = $derived(
    tierRequired || (!unsupportedSelection && selectedFit?.refusal_class === "entitlement"),
  );
  $effect(() => {
    offeringReady = !loading && !loadFailed && !!provider && !!offering;
    return () => { offeringReady = false; };
  });
  const providerPackage = $derived(
    config.providerId ? offering?.provider_packages?.[config.providerId] : undefined,
  );
  const matchingFit = $derived(
    selectedFit && selectedFit.specs?.memory_mb > 0
      ? selectedFit
      : undefined,
  );
  const exactSpecs = $derived({
    sku:
      matchingFit?.sku ||
      matchingFit?.template ||
      providerPackage?.sku ||
      providerPackage?.template,
    vcpus: matchingFit?.specs.cpu_cores ?? providerPackage?.vcpus,
    memory_mb: matchingFit?.specs.memory_mb ?? providerPackage?.memory_mb,
    disk_gb: matchingFit?.specs.disk_gb ?? providerPackage?.disk_gb,
  });
  const region = $derived(
    config.managedLocation
      ? managedLocationPlace(config.managedLocation, getLocale())
      : managedProviderPlace(
          config.providerId,
          getLocale(),
          matchingFit?.location ||
            (config.providerId === "ionos" && config.ionosDatacenter) ||
            providerPackage?.region,
        ),
  );

  const showsSpecs = $derived(
    Boolean(
      exactSpecs.sku ||
        exactSpecs.vcpus ||
        exactSpecs.memory_mb ||
        exactSpecs.disk_gb ||
        region,
    ),
  );

  const choice = new ManagedProviderChoice({
    config: () => config,
    providers: () => providers,
    offering: () => offerings.find((item) => item.id === config.runtimeOfferingId),
    serverFit: () => serverFit,
    select: (next) => onselect(next, false),
  });

  const pauseScope = $derived(managedCreationScope(config, selectedFit));
  const pause = $derived(managedCreationPauses.get(pauseScope));

  let optionsPanel: HTMLDivElement;
  let checking = $state(false);
  const lifetime = new AbortController();
  onDestroy(() => lifetime.abort());

  async function retryInheritedSize(button: HTMLButtonElement) {
    const retry = offeringField.retry;
    if (checking || !retry) return;
    const hadFocus = document.activeElement === button;
    checking = true;
    try {
      await retry(lifetime.signal);
      await tick();
      // Replacing the retry action drops focus to the document. Leave a
      // deliberate move to any other control alone.
      if (
        hadFocus && !button.isConnected && !offeringField.invalid &&
        document.activeElement === document.body && optionsPanel?.isConnected
      ) optionsPanel.focus({ preventScroll: true });
    } finally {
      checking = false;
    }
  }

  async function loadOfferings() {
    loading = true;
    loadFailed = false;
    try {
      offerings = await getMonthlyRuntimeOfferings();
    } catch {
      loadFailed = true;
    } finally {
      loading = false;
    }
  }
  onMount(() => {
    void loadOfferings();
  });
</script>

<div
  bind:this={optionsPanel}
  role="group"
  aria-label={tr("wizard.server.managed.details")}
  tabindex="-1"
  class="managed-options"
  data-testid="managed-provider-selector"
  data-offering-id={!offeringField.invalid && offeringReady && allowanceVerified ? offering?.id : undefined}
>
  {#if offeringField.invalid}
    <div>
      <WizardFieldError field={offeringField} />
      {#if offeringField.retry}
        <button
          type="button"
          class="text-sm text-primary underline underline-offset-2"
          data-testid="managed-offering-retry"
          aria-describedby={offeringField.describedBy()}
          aria-disabled={checking}
          aria-busy={checking}
          onclick={(event) => void retryInheritedSize(event.currentTarget)}
        >
          <span aria-live="polite">
            {tr(checking ? "wizard.server.managed.loadingSpecs" : "wizard.server.managed.retry")}
          </span>
        </button>
      {/if}
    </div>
  {:else}
    {@render availableOptions()}
  {/if}
</div>

{#snippet availableOptions()}
  {#if isManagedCreationHeld(pause) && pause && pauseScope}
    <ManagedCreationPauseNotice
      {pause}
      provider={provider?.label ?? pause.provider_id}
      everywhere={choice.noneFree && !config.managedLocation}
      onrefresh={() => choice.refresh()}
    />
  {/if}
  {#if source.invalid && !loading && !loadFailed && !needsAllYouNeed}
    <p class="text-sm text-destructive" role="alert" tabindex="-1" id={source.errorId}>
      {#if unsupportedSelection}{tr("layout.expansion.size")} · {tr("box.choose")}
      {:else}{source.message}{/if}
    </p>
  {/if}
  {#if (fitEnabled || config.runtimeOfferingId !== "monthly-runtime-standard") && !loading && !loadFailed}
    <label class="block space-y-1 text-sm">
      <span>{tr("layout.expansion.size")}</span>
      <select
        aria-invalid={source.invalid ? "true" : undefined}
        aria-describedby={source.describedBy()}
        data-testid="managed-runtime-offering" class="w-full rounded-md border border-border bg-background p-2" value={unsupportedSelection ? "" : config.runtimeOfferingId}
        onchange={(event) => { config.runtimeOfferingId = readRuntimeOfferingID(event.currentTarget.value); }}>
        {#if unsupportedSelection}
          <option value="" disabled>{tr("box.choose")}…</option>
        {/if}
        {#each availableOfferings as item (item.id)}
          {@const pkg = config.providerId ? item.provider_packages?.[config.providerId] : undefined}
          <option value={item.id}>
            {item.name}{pkg?.sku ? ` · ${pkg.sku}` : ""}{item.id !== "monthly-runtime-standard" ? ` · ${tr("wizard.server.managed.requiresAllYouNeed")}` : ""}
          </option>
        {/each}
      </select>
      <span class="block text-muted-foreground">{tr("layout.expansion.entitlement")}</span>
    </label>
  {/if}
  {#if needsAllYouNeed}
    <span
      class="block text-destructive"
      data-testid="managed-offering-entitlement-required"
      id={source.invalid && !loading && !loadFailed ? source.errorId : undefined}
      tabindex="-1"
    >
      {tr(source.invalid ? "wizard.server.managed.entitlementRequiredNote" : "wizard.server.fit.reason.entitlement")}
    </span>
  {/if}
  <section class="server-summary">
    <header class="server-identity">
      {#if provider}
        <span class="provider-logo"
          ><BrandLogoScope domain={provider.domain} logoUrl={provider.logoUrl}
            ><BrandLogoIcon
              class="h-9 w-9"
              fallbackLabel={provider.label}
            /></BrandLogoScope
          ></span
        >
      {/if}
      <div>
        <h4>
          {offering?.name || (unsupportedSelection ? tr("wizard.server.managed.details") : config.runtimeOfferingId)}
        </h4>
        {#if exactSpecs.sku}
          <p class="sku-label" data-testid="managed-server-sku">{exactSpecs.sku}</p>
        {/if}
        {#if provider}<a
            href={provider.website}
            target="_blank"
            rel="noopener noreferrer"
            >{tr("wizard.server.managed.poweredBy")}
            {provider.label}<ArrowUpRight size={13} aria-hidden="true" /></a
          >{/if}
      </div>
      {#if allowanceVerified && offeringReady && !fitEnabled && !needsAllYouNeed && !isManagedCreationHeld(pause)}
        <span class="included"><Check size={13} aria-hidden="true" />{tr("wizard.server.managed.available")}</span>
      {/if}
    </header>
    <p class="description">{tr("wizard.server.cloud.info")}</p>
    {#if loading}
      <p class="loading" role="status" id={source.invalid ? source.errorId : undefined} tabindex="-1">
        {tr("wizard.server.managed.loadingSpecs")}
      </p>
    {:else if showsSpecs && !loadFailed}
      <dl class="server-specs" data-testid="managed-server-specs">
        {#if exactSpecs.vcpus}<div>
            <dt><Cpu size={15} aria-hidden="true" />vCPU</dt>
            <dd>{exactSpecs.vcpus}</dd>
          </div>{/if}
        {#if exactSpecs.memory_mb}<div>
            <dt><MemoryStick size={15} aria-hidden="true" />RAM</dt>
            <dd>
              {tr("ui.managed.sizeGiB", {
                size: exactSpecs.memory_mb / 1024,
              })}
            </dd>
          </div>{/if}
        {#if exactSpecs.disk_gb}<div>
            <dt>
              <HardDrive size={15} aria-hidden="true" />{tr(
                "wizard.server.hypervisor.disk",
              )}
            </dt>
            <dd>{tr("ui.managed.sizeGB", { size: exactSpecs.disk_gb })}</dd>
          </div>{/if}
        {#if region}<div>
            <dt>
              <MapPin size={15} aria-hidden="true" />{tr(
                "wizard.server.managed.location",
              )}
            </dt>
            <dd>{region}</dd>
          </div>{/if}
      </dl>
    {:else if loadFailed}
      <p class="loading" role="status" id={source.invalid ? source.errorId : undefined} tabindex="-1">
        {tr("wizard.server.managed.specsUnavailable")}
        <button type="button" onclick={() => void loadOfferings()}
          >{tr("wizard.server.managed.retry")}</button
        >
      </p>
    {/if}
  </section>

  {#if choice.locations.length}
    <fieldset class="choices" data-testid="managed-location-selector">
      <legend>{tr("wizard.server.managed.location")}</legend>
      {#each choice.locations as item (item.id)}
        {@const state = choice.locationState(item)}
        {@const selected = choice.location?.id === item.id}
        <label
          data-testid={`managed-location-${item.id}`}
          data-state={state}
          class:unavailable={state !== "open" && !selected}
        >
          <input
            type="radio"
            name="managed-location"
            data-provider-hold={selected && state === "closed" ? "" : undefined}
            value={item.id}
            checked={selected}
            disabled={state !== "open" && !selected}
            onchange={() => {
              onedit?.();
              choice.chooseLocation(item);
            }}
          />
          <span>
            <strong>{managedLocationContinent(item, getLocale())}</strong>
            <span class="place">{managedLocationPlace(item, getLocale())}</span>
            {#if state === "closed"}
              <span class="place">{tr("wizard.server.managed.locations.closed")}</span>
            {/if}
          </span>
        </label>
      {/each}
    </fieldset>
  {/if}

  {#if !choice.noneFree}
    {#if providerField.invalid}
      <div data-testid="managed-provider-reselection-required">
        <WizardFieldError field={providerField} />
      </div>
    {/if}
    <section class="provider-settings">
      <div class="provider-content">
        <div class="provider-copy">
          <h4 class="tip-heading">
            {tr("wizard.server.managed.provider")}<InfoTip
              topic={tr("wizard.server.managed.provider")}
              text={tr("wizard.tip.managedProvider")}
              docs={NODE_GUIDES.managedProviders}
            />
          </h4>
          {#if choice.checked}
            <p>{tr("wizard.server.managed.providerChoice")}</p>
          {:else}
            <p role="status">{tr("wizard.server.managed.providerChecking")}</p>
          {/if}
          {#if choice.replaced}
            <p role="status" data-testid="managed-provider-replaced">
              {tr("wizard.server.managed.providerReplaced", {
                previous: choice.replaced,
                provider: provider?.label ?? "",
              })}
            </p>
          {/if}
        </div>
        <fieldset
          class="choices"
          aria-busy={!choice.checked}
          aria-describedby={providerField.describedBy()}
        >
          <legend class="sr-only">{tr("wizard.server.managed.provider")}</legend>
          {#each choice.shown as item (item.value)}
            <label
              data-testid={`managed-provider-${item.value}`}
              class:unavailable={!choice.checked}
            >
              <input
                type="radio"
                name="managed-provider"
                value={item.value}
                checked={!loading && !providerField.invalid && config.providerId === item.value}
                disabled={!choice.checked}
                onchange={() => {
                  choice.replaced = "";
                  onselect(item.value);
                }}
              />
              <BrandLogoScope domain={item.domain} logoUrl={item.logoUrl}
                ><BrandLogoIcon
                  class="h-6 w-6"
                  fallbackLabel={item.label}
                /></BrandLogoScope
              >
              <strong>{item.label}</strong>
            </label>
          {/each}
        </fieldset>
        {#if !fitEnabled && config.runtimeOfferingId === "monthly-runtime-standard"}
          <p class="scope-note">
            {tr("wizard.server.managed.moreOptionsPending")}
          </p>
        {/if}
      </div>
    </section>
  {/if}
{/snippet}

<style>
  .managed-options {
    display: grid;
    gap: 28px;
    padding-block: 4px 8px;
  }
  .server-summary {
    display: grid;
    gap: 18px;
  }
  .server-identity {
    display: flex;
    gap: 14px;
    flex-wrap: wrap;
    align-items: center;
  }
  .provider-logo {
    display: grid;
    place-items: center;
    width: 42px;
    height: 42px;
  }
  .tip-heading {
    display: flex;
    align-items: center;
    gap: 2px;
  }
  h4 {
    font-size: 17px;
    font-weight: 550;
    letter-spacing: -0.02em;
  }
  .sku-label {
    font-size: 12px;
    font-weight: 550;
    color: var(--foreground);
    margin-top: 2px;
  }
  .server-identity a {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    color: var(--muted-foreground);
    margin-top: 4px;
    text-underline-offset: 3px;
  }
  .server-identity a:hover {
    color: var(--foreground);
    text-decoration: underline;
  }
  .included {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    margin-inline-start: auto;
    font-size: 11px;
    color: var(--primary);
  }
  .description,
  .provider-content p {
    font-size: 13px;
    line-height: 1.65;
    color: var(--muted-foreground);
    max-width: 70ch;
  }
  .server-specs {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(130px, 1fr));
    border-block: 1px solid var(--border);
  }
  .server-specs div {
    position: relative;
    padding: 17px 20px 17px 0;
  }
  .server-specs div + div {
    padding-inline-start: 20px;
  }
  .server-specs div + div::before {
    content: "";
    position: absolute;
    inset-block: 15px;
    inset-inline-start: 0;
    width: 1px;
    background: var(--border);
  }
  dt {
    display: flex;
    align-items: center;
    gap: 8px;
    color: var(--muted-foreground);
    font-size: 11px;
  }
  dd {
    font-size: 18px;
    font-weight: 550;
    margin-top: 8px;
  }
  .provider-settings {
    display: grid;
    gap: 22px;
  }
  .provider-content {
    display: grid;
    gap: 20px;
  }
  .provider-copy h4 {
    font-size: 14px;
  }
  .provider-copy p {
    margin-top: 5px;
  }
  .choices {
    display: flex;
    flex-wrap: wrap;
    gap: 22px;
    border-bottom: 1px solid var(--border);
  }
  .choices label {
    display: flex;
    align-items: center;
    gap: 9px;
    min-height: 42px;
    padding: 0 2px 10px;
    color: var(--muted-foreground);
    cursor: pointer;
  }
  .choices input {
    accent-color: var(--primary);
  }
  .choices label:has(input:checked) {
    color: var(--foreground);
  }
  .choices label.unavailable {
    cursor: not-allowed;
  }
  .choices strong {
    font-size: 13px;
  }
  .choices legend:not(:global(.sr-only)) {
    font-size: 14px;
    font-weight: 550;
    margin-bottom: 8px;
  }
  .place {
    display: block;
    font-size: 12px;
  }
  .choices label > :global(svg:last-child) {
    color: var(--primary);
  }
  .scope-note {
    padding-top: 2px;
  }
  .loading {
    color: var(--muted-foreground);
    font-size: 12px;
    padding-block: 12px;
  }
  .loading button {
    color: var(--primary);
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  button:focus-visible,
  a:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
  .choices input:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
  @container (max-width: 660px) {
    .included {
      width: 100%;
      margin-inline-start: 56px;
    }
    .server-specs {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
    .server-specs div:nth-child(odd) {
      padding-inline-start: 0;
    }
    .server-specs div:nth-child(odd)::before {
      display: none;
    }
    .server-specs div:nth-child(n + 3) {
      border-top: 1px solid var(--border);
    }
  }
</style>
