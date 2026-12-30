<script lang="ts">
  import type {
    CanonicalService,
    ServiceApplication,
  } from "#lib/api/services.js";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import { stateLabel, tr } from "#lib/i18n.svelte.js";
  import {
    serviceCardLabels,
    serviceCardLogoDomain,
    serviceCardLogoSrc,
    serviceCardStatus,
    serviceCardStatusMessage,
    serviceCardUpdate,
    serviceCardUpdateClass,
    serviceCardVersion,
    serviceIsLocked,
    serviceLockReason,
  } from "#lib/service-card-adapter.js";
  import {
    actionLabel,
    type componentCardActions,
  } from "#lib/services/application-actions.js";
  import { componentState } from "#lib/services/application-card.js";
  import {
    actionFailed,
    actionState,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import {
    ServiceCard,
    type ServicePlacement,
  } from "@kombiverselabs/ui/service";
  import { EmptyState } from "@kombiverselabs/ui/states";

  interface Props {
    application: ServiceApplication;
    tracker: ServiceActionTracker;
    componentPlacement: (component: CanonicalService) => ServicePlacement;
    componentActions: (
      component: CanonicalService,
    ) => ReturnType<typeof componentCardActions>;
  }

  let { application, tracker, componentPlacement, componentActions }: Props =
    $props();
</script>

<div data-testid="application-panel-components">
  {#if application.components.length === 0}
    <EmptyState title={tr("ui.serviceDetail.components.empty")} />
  {:else}
    <div class="grid gap-4 md:grid-cols-2 2xl:grid-cols-3">
      {#each application.components as component (component.id)}
        {@const job = tracker.jobs[component.id]}
        {@const componentStatus = serviceCardStatus({
          status: componentState(component),
          management_state: component.management_state,
        })}
        <BrandLogoScope
          domain={serviceCardLogoDomain(
            component.catalog,
            component.service_key,
            component.name,
          )}
        >
          <div
            data-testid="application-component"
            data-service-id={component.id}
          >
            <ServiceCard
              name={component.name || component.service_key}
              description={[component.service_key, component.role]
                .filter(Boolean)
                .join(" · ")}
              icon={BrandLogoIcon}
              logoSrc={serviceCardLogoSrc(
                serviceCardLogoDomain(
                  component.catalog,
                  component.service_key,
                  component.name,
                ),
                { catalog: component.catalog },
              )}
              version={serviceCardVersion(component.version)}
              update={serviceCardUpdate(component.version)}
              class={serviceCardUpdateClass(component.version)}
              labels={serviceCardLabels()}
              placement={componentPlacement(component)}
              status={componentStatus}
              statusLabel={stateLabel(componentState(component))}
              statusMessage={serviceCardStatusMessage({
                status: componentState(component),
                management_state: component.management_state,
              })}
              managementLabel={component.management_state === "managed"
                ? tr("ui.services.stacked")
                : tr("ui.services.unstacked")}
              desiredState={component.desired_state !== component.observed_state
                ? component.desired_state || undefined
                : undefined}
              observedState={component.desired_state !==
              component.observed_state
                ? component.observed_state || undefined
                : undefined}
              locked={serviceIsLocked(component.mutation_lock)}
              lockedReason={serviceLockReason(component.mutation_lock)}
              actions={componentActions(component)}
            />
            {#if job && (job.action !== "logs" || actionFailed(job))}
              <div
                class="mt-2 rounded border p-2 text-xs {actionState(job) ===
                'pending_verification'
                  ? 'border-warning/50 bg-warning/10'
                  : 'border-border/70 bg-muted/25'}"
                role={actionFailed(job) ? "alert" : "status"}
              >
                <p class="font-medium text-foreground">
                  {actionLabel(job.action)}: {stateLabel(actionState(job))}
                  {#if job.converging}{tr("ui.services.verifying")}{/if}
                </p>
                {#if job.detail}<p class="mt-1 text-muted-foreground">
                    {job.detail}
                  </p>{/if}
              </div>
            {/if}
          </div>
        </BrandLogoScope>
      {/each}
    </div>
  {/if}
</div>
