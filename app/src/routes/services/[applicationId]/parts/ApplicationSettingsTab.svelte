<script lang="ts">
  import {
    isManagedHomeAssistant,
    type CanonicalService,
    type ServiceApplication,
  } from "#lib/api/services.js";
  import HouseholdRoomsLink from "#lib/components/HouseholdRoomsLink.svelte";
  import ServiceAdoptedAccess from "#lib/components/ServiceAdoptedAccess.svelte";
  import ServiceHomeAssistantConnector from "#lib/components/ServiceHomeAssistantConnector.svelte";
  import ServiceAdoptionConsentDialog from "#lib/components/inventory/ServiceAdoptionConsentDialog.svelte";
  import ServiceExpectedEffectDialog from "#lib/components/inventory/ServiceExpectedEffectDialog.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { stateLabel, tr } from "#lib/i18n.svelte.js";
  import {
    serviceIsLocked,
    serviceLockReason,
    type GovernedServiceAction,
  } from "#lib/service-card-adapter.js";
  import { adoptionUnavailableReason } from "#lib/services/application-actions.js";
  import { localReadBindingKey } from "#lib/services/local-read.js";
  import {
    isActionActive,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import type { applicationRemoval } from "#lib/services/use-case-owner.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { Trash2 } from "@lucide/svelte";

  interface Props {
    application: ServiceApplication;
    componentCount: number;
    tracker: ServiceActionTracker;
    removal?: ReturnType<typeof applicationRemoval>;
    onReloadQuietly: () => Promise<void>;
    onRequestComponentAction: (
      component: CanonicalService,
      action: GovernedServiceAction,
    ) => void;
    onOpenAdoption: (service: CanonicalService, release: boolean) => void;
  }

  let {
    application,
    componentCount,
    tracker,
    removal,
    onReloadQuietly,
    onRequestComponentAction,
    onOpenAdoption,
  }: Props = $props();
  let consentFor = $state<CanonicalService | null>(null);
  let effectForId = $state<string | null>(null);
  const effectFor = $derived(
    effectForId
      ? (application.components.find((c) => c.id === effectForId) ?? null)
      : null,
  );
</script>

<div class="space-y-4" data-testid="application-panel-settings">
  {#if application.components.length === 0}
    <EmptyState size="inline" title={tr("ui.serviceDetail.components.empty")} />
  {/if}
  {#each application.components as component (component.id)}
    {@const locked = serviceIsLocked(component.mutation_lock)}
    {@const job = tracker.jobs[component.id]}
    {@const managedHome = isManagedHomeAssistant(component)}
    {@const name = component.name || component.service_key}
    <article
      class="service-settings"
      data-testid="application-settings-component"
      data-service-id={component.id}
      aria-label={name}
    >
      {#if componentCount > 1 || name !== application.display_name}
        <h3 class="mb-1 text-sm font-semibold [overflow-wrap:anywhere]">
          <bdi>{name}</bdi>
        </h3>
      {/if}

      {#if managedHome}
        {#key `${component.server_id}:${component.id}:${locked}`}
          <ServiceHomeAssistantConnector
            service={component}
            disabled={locked || isActionActive(job)}
            onsettled={onReloadQuietly}
          />
        {/key}
      {/if}

      {#if component.adoption?.consent_required}
        <div
          class="mb-3 space-y-2 text-sm"
          data-testid="adoption-consent-missing"
        >
          <p>{tr("ui.services.adoptionConsent.missing")}</p>
          <div class="flex flex-wrap items-center gap-2">
            <Button
              variant="primary"
              size="sm"
              testId="review-adoption-consent"
              onclick={() => (consentFor = component)}
              >{tr("ui.services.adoptionConsent.review")}</Button
            >
            <Button
              variant="secondary"
              size="sm"
              testId="end-local-read-consent-ended"
              onclick={() => (effectForId = component.id)}
              >{tr("ui.localRead.endWhenEnded")}</Button
            >
          </div>
        </div>
      {/if}

      {#if component.adoption?.consent_required || component.adoption?.consent_given}
        {#key component.id}
          <ServiceAdoptedAccess serviceId={component.id} />
        {/key}
      {:else if component.management_state === "observed" && component.catalog?.id === "home-assistant"}
        <div class="mb-3 space-y-2">
          <HouseholdRoomsLink />
          <div>
            <Button
              variant="secondary"
              size="sm"
              testId="end-local-read-adoption-ended"
              onclick={() => (effectForId = component.id)}
              >{tr("ui.localRead.endWhenEnded")}</Button
            >
          </div>
        </div>
      {/if}
      {#if component.adoption?.consent_given}
        <Button
          variant="secondary"
          size="sm"
          testId="name-expected-effect"
          onclick={() => (effectForId = component.id)}
          >{tr("ui.expectedEffect.open")}</Button
        >
      {/if}

      <details class="component-facts text-sm" open={locked || !managedHome}>
        <summary class="cursor-pointer font-medium">
          {tr("ui.servicesApplicationId.management")}
        </summary>
        {#if !managedHome}
          <p class="text-sm text-muted-foreground">
            {tr("ui.services.mutationsRequireOwnerApprovalA")}
          </p>
        {/if}
        <div class="mt-2 flex flex-wrap items-center gap-2">
          <span class={locked ? "text-foreground" : "text-muted-foreground"}>
            {locked
              ? (serviceLockReason(component.mutation_lock) ??
                tr("ui.serviceCardAdapter.locked"))
              : tr("ui.serviceDetail.settings.unlocked")}
          </span>
          {#if locked && component.allowed_actions.includes("unfreeze")}
            <Button
              variant="secondary"
              size="sm"
              disabled={isActionActive(job)}
              onclick={() => onRequestComponentAction(component, "unfreeze")}
              >{tr("ui.serviceDetail.settings.unlock")}</Button
            >
          {:else if !locked && component.allowed_actions.includes("freeze")}
            <Button
              variant="secondary"
              size="sm"
              disabled={isActionActive(job)}
              onclick={() => onRequestComponentAction(component, "freeze")}
              >{tr("ui.serviceDetail.settings.lock")}</Button
            >
          {:else}
            <p class="text-xs text-muted-foreground">
              {tr("ui.serviceDetail.settings.lockUnavailable")}
            </p>
          {/if}

          {#if component.management_state === "observed"}
            <Button
              variant="primary"
              size="sm"
              testId="stack-it-component"
              disabled={!component.adoption?.preview_available}
              onclick={() => onOpenAdoption(component, false)}
              >{tr("ui.services.stackIt")}</Button
            >
            {#if !component.adoption?.preview_available}
              <p class="w-full text-xs text-muted-foreground">
                {adoptionUnavailableReason(component.adoption)}
              </p>
            {/if}
          {/if}
          {#if component.adoption?.consent_given}
            <Button
              variant="secondary"
              size="sm"
              testId="show-adoption-consent"
              onclick={() => (consentFor = component)}
              >{tr("ui.services.adoptionConsent.show")}</Button
            >
          {/if}
          {#if component.adoption?.release_available}
            <Button
              variant="secondary"
              size="sm"
              onclick={() => onOpenAdoption(component, true)}
              >{tr("ui.services.releaseBinding")}</Button
            >
          {/if}
        </div>
        {#if !managedHome}
          <p
            class="mt-3 font-mono text-xs text-muted-foreground [overflow-wrap:anywhere]"
          >
            <bdi dir="ltr">{component.service_key}</bdi>
          </p>
        {/if}
        <dl class="mt-4 grid gap-3 text-sm sm:grid-cols-2 lg:grid-cols-4">
          {#if component.role || !managedHome}
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.role")}
              </dt>
              <dd>
                {component.role
                  ? stateLabel(component.role)
                  : tr("ui.serviceDetail.settings.unclassified")}
              </dd>
            </div>
          {/if}
          {#if component.lifecycle || !managedHome}
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.lifecycle")}
              </dt>
              <dd>
                {component.lifecycle
                  ? stateLabel(component.lifecycle)
                  : tr("ui.common.unknown")}
              </dd>
            </div>
          {/if}
          {#if component.operational_impact || !managedHome}
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.impact")}
              </dt>
              <dd>
                {component.operational_impact
                  ? stateLabel(component.operational_impact)
                  : tr("ui.common.unknown")}
              </dd>
            </div>
          {/if}
          <div>
            <dt class="text-muted-foreground">
              {tr("ui.servicesApplicationId.source")}
            </dt>
            <dd>
              {component.source === "stackkits-inventory"
                ? "StackKits"
                : stateLabel(component.source)}
            </dd>
          </div>
        </dl>
      </details>
    </article>
  {/each}
  {#if removal}
    <!-- Danger zone last: removing the app removes its use case. -->
    <section
      class="flex flex-wrap items-center gap-3 pt-2"
      data-testid="application-remove"
    >
      <div class="min-w-0 flex-1">
        <h3 class="text-sm font-semibold">
          {tr("ui.services.removeTitle", {
            name: application.display_name,
          })}
        </h3>
        <p class="text-xs text-muted-foreground">
          {removal.disabledReason ?? tr("ui.services.removeLead")}
        </p>
      </div>
      <span class="contents" data-testid="application-remove-start">
        <LinkButton
          href={removal.href ?? ""}
          disabled={!removal.href}
          variant="destructive"
          size="sm"
        >
          <Trash2 class="h-4 w-4" aria-hidden="true" />
          {tr("ui.services.remove")}
        </LinkButton>
      </span>
    </section>
  {/if}
</div>

{#if effectFor}
  {#key localReadBindingKey( { authenticated: authStore.isAuthenticated, subject: authStore.currentUser?.sub, tenantId: authStore.currentUser?.tenantId, orgId: authStore.currentUser?.orgId, service: effectFor } )}
    <ServiceExpectedEffectDialog
      service={effectFor}
      onClose={() => (effectForId = null)}
      onComplete={onReloadQuietly}
    />
  {/key}
{/if}
{#if consentFor}
  <ServiceAdoptionConsentDialog
    service={consentFor}
    onClose={() => (consentFor = null)}
    onComplete={onReloadQuietly}
  />
{/if}

<style>
  .service-settings {
    min-inline-size: 0;
    padding-block: 0.5rem;
    border-block-end: 1px solid var(--border);
  }

  .service-settings :global([data-testid="home-assistant-local"]) {
    border-block-end: 1px solid var(--border);
    padding-block-end: 1rem;
    margin-block-end: 0.5rem;
  }

  .component-facts summary {
    min-block-size: 44px;
    align-content: center;
  }

  .component-facts dd {
    overflow-wrap: anywhere;
  }

  @container service-detail (max-width: 20rem) {
    .service-settings {
      padding-block-start: 0;
    }
  }
</style>
