<script lang="ts">
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import { applicationEntryUrl } from "#lib/dashboard/homelab-model.js";
  import { stateLabel, tr, trn } from "#lib/i18n.svelte.js";
  import {
    openServiceUrl,
    serviceCardLabels,
    serviceCardLogo,
    serviceCardMeta,
    serviceCardName,
    serviceCardPlacement,
    serviceCardStatus,
    serviceOpenUrl,
  } from "#lib/service-card-adapter.js";
  import { ServiceCardCompact } from "@kombiverselabs/ui/service";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { AlertTriangle, ChevronDown, ClipboardCheck } from "@lucide/svelte";

  type ServerServiceItem = StackServerDetailsPayload["services"][number];

  interface Props {
    appServices: ServerServiceItem[];
    hostUnits: ServerServiceItem[];
    hostUnitsFailing: number;
  }

  let { appServices, hostUnits, hostUnitsFailing }: Props = $props();
</script>

<!-- Boxless section (operator direction 2026-08-19) -->
<section>
  <div class="mb-4 flex items-center gap-2">
    <ClipboardCheck class="h-5 w-5 text-info" />
    <h2 class="text-lg font-semibold text-foreground">
      {tr("ui.services.services")}
    </h2>
  </div>
  {#if appServices.length === 0 && hostUnits.length === 0}
    <EmptyState
      size="inline"
      title={tr("ui.stacksIdServersServerId.noServicePlacementIsRecorded")}
    />
  {:else}
    <div class="grid gap-2 md:grid-cols-2">
      {#each appServices as service (service.id || service.name)}
        {@const entryUrl = applicationEntryUrl(
          [service],
          serviceOpenUrl({ open_url: service.url }),
        )}
        {@const logo = serviceCardLogo(
          service.catalog,
          service.name,
          [service.name, service.display_name, service.type],
          // The card's logo sits on a light plate in every theme.
          "light",
        )}
        <BrandLogoScope domain={logo.domain} logoUrl={logo.src}>
          <ServiceCardCompact
            name={serviceCardName(service)}
            meta={serviceCardMeta(service)}
            icon={BrandLogoIcon}
            placement={serviceCardPlacement(service)}
            status={serviceCardStatus(service)}
            showGrip={false}
            labels={serviceCardLabels()}
            onOpen={entryUrl
              ? () => openServiceUrl({ url: entryUrl })
              : undefined}
          />
        </BrandLogoScope>
      {/each}
    </div>
  {/if}
  {#if hostUnits.length > 0}
    <details
      class="group mt-6 rounded-xl border border-border/60 bg-card"
      data-testid="server-host-units"
    >
      <summary
        class="flex cursor-pointer list-none items-center justify-between gap-3 px-4 py-3 text-sm"
      >
        <span class="shrink-0 font-medium text-foreground">
          {tr("ui.services.hostUnits", { count: hostUnits.length })}
        </span>
        <span class="flex min-w-0 items-center gap-3">
          {#if hostUnitsFailing > 0}
            <span class="flex items-center gap-1.5 text-destructive">
              <AlertTriangle class="size-4 shrink-0" aria-hidden="true" />
              {trn("ui.services.hostUnitsFailing", hostUnitsFailing)}
            </span>
          {/if}
          <ChevronDown
            class="size-4 shrink-0 text-muted-foreground transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
        </span>
      </summary>
      <ul
        class="grid gap-1 border-t border-border/50 p-4 text-sm md:grid-cols-2"
      >
        {#each hostUnits as service (service.id || service.name)}
          <li class="flex items-center justify-between gap-3">
            <span class="min-w-0 truncate font-mono text-xs text-foreground">
              {service.display_name || service.name}
            </span>
            <span class="shrink-0 text-xs text-muted-foreground">
              {stateLabel(service.status)}
            </span>
          </li>
        {/each}
      </ul>
    </details>
  {/if}
</section>
