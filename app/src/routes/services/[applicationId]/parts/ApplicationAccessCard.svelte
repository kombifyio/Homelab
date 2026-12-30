<script lang="ts">
  import type { ServerAccess } from "#lib/api/server-access.js";
  import type {
    CanonicalService,
    ServiceApplication,
  } from "#lib/api/services.js";
  import ConnectDevicesGuide from "#lib/components/dashboard/ConnectDevicesGuide.svelte";
  import { terminalFactText } from "#lib/components/server-access/terminal-facts.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { stateLabel, tr } from "#lib/i18n.svelte.js";
  import { openServiceUrl } from "#lib/service-card-adapter.js";
  import type { buildConnectDevicesConfig } from "#lib/services/application-access.js";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import { ExternalLink, TerminalSquare } from "@lucide/svelte";
  import type {
    AccessUrlEntry,
    TerminalTargetEntry,
  } from "./detail-helpers.js";

  interface Props {
    application: ServiceApplication;
    baseOpenUrl?: string;
    openUrl?: string;
    accessUrls: AccessUrlEntry[];
    terminalTargets: TerminalTargetEntry[];
    serverAccess: ServerAccess | null;
    serverAccessLoading: boolean;
    terminalEnabled: boolean;
    terminalFactsOn: boolean;
    terminalOpens: (component: CanonicalService) => boolean;
    onOpenComponentTerminal: (component: CanonicalService) => void;
    connectGuide?: ReturnType<typeof buildConnectDevicesConfig>;
  }

  let {
    application,
    baseOpenUrl,
    openUrl,
    accessUrls,
    terminalTargets,
    serverAccess,
    serverAccessLoading,
    terminalEnabled,
    terminalFactsOn,
    terminalOpens,
    onOpenComponentTerminal,
    connectGuide,
  }: Props = $props();
</script>

<KfCardShell
  tag="section"
  accent="muted"
  class="p-4"
  aria-labelledby="access-title"
>
  <h2 id="access-title" class="text-base font-semibold">
    {tr("ui.serviceDetail.access.title")}
  </h2>
  <div class="mt-3 flex flex-wrap items-center gap-3">
    {#if application.access.address || openUrl}
      <span class="min-w-0 flex-1 truncate font-mono text-sm"
        >{baseOpenUrl ?? application.access.address}</span
      >
      {#if openUrl}
        <Button size="sm" onclick={() => openServiceUrl({ url: openUrl })}>
          <ExternalLink class="h-3.5 w-3.5" />
          {tr("ui.servicesApplicationId.openService")}
        </Button>
      {/if}
    {:else}
      <p class="text-sm text-muted-foreground">
        {stateLabel(
          application.access.reason ||
            tr("ui.servicesApplicationId.noReachableAddressReported"),
        )}
      </p>
    {/if}
  </div>
  {#if application.access.kind !== "unavailable"}
    <p
      class="mt-2 text-xs text-muted-foreground"
      data-testid="application-access-kind"
    >
      {application.access.kind === "public"
        ? tr("ui.servicesApplicationId.addressOpensApp")
        : application.access.kind === "internal"
          ? tr("ui.services.internalAddressOnlyOpenIt")
          : tr("ui.servicesApplicationId.addressUnknown")}
    </p>
  {/if}
  {#if accessUrls.length > 0}
    <ul class="mt-3 space-y-1.5">
      {#each accessUrls as entry (entry.component.id)}
        <li
          class="flex items-center gap-2 rounded-md bg-muted/30 px-2.5 py-1.5 text-xs"
        >
          <span class="font-medium">{entry.component.name}</span>
          <span class="min-w-0 flex-1 truncate font-mono text-muted-foreground"
            >{entry.displayUrl}</span
          >
          <Button
            variant="ghost"
            size="sm"
            onclick={() => openServiceUrl({ url: entry.url })}
            >{tr("ui.services.open")}</Button
          >
        </li>
      {/each}
    </ul>
  {/if}

  {#if terminalTargets.length > 0}
    <div
      class="mt-4 space-y-2 border-t border-border/60 pt-4"
      data-testid="application-container-terminal"
    >
      <div class="flex items-center justify-between gap-2">
        <span class="text-xs font-medium text-foreground">
          {tr("ui.serviceDetail.access.containerTerminal")}
        </span>
        {#if terminalFactsOn}
          {#if serverAccess && !serverAccess.application_terminal.available}
            <span
              class="text-xs text-muted-foreground"
              data-testid="application-terminal-reason"
            >
              {terminalFactText(serverAccess.application_terminal.reason)}
            </span>
          {/if}
        {:else if !serverAccessLoading && !terminalEnabled}
          <span class="text-xs text-muted-foreground">
            {terminalFactText(
              serverAccess?.application_terminal.reason ?? "",
            ) || tr("ui.serverAccessActions.terminalAccessIsUnavailable")}
          </span>
        {/if}
      </div>
      <ul class="space-y-1.5">
        {#each terminalTargets as entry (entry.component.id)}
          <li
            class="flex flex-wrap items-center gap-x-2 gap-y-1 rounded-md bg-muted/30 px-2.5 py-1.5 text-xs"
          >
            <span
              class="min-w-0 flex-1 basis-40 truncate font-mono text-foreground"
              >{entry.container}</span
            >
            {#if !terminalFactsOn || terminalOpens(entry.component)}
              <Button
                variant="secondary"
                size="sm"
                disabled={!terminalFactsOn &&
                  (serverAccessLoading || !terminalEnabled)}
                testId="application-open-terminal"
                onclick={() => onOpenComponentTerminal(entry.component)}
              >
                <TerminalSquare class="h-3.5 w-3.5" />
                {tr("ui.serverAccessActions.openTerminal")}
              </Button>
            {:else if serverAccess?.application_terminal.available && entry.component.terminal}
              <span
                class="text-muted-foreground"
                data-testid="application-container-terminal-reason"
                >{terminalFactText(entry.component.terminal.reason)}</span
              >
            {/if}
          </li>
        {/each}
      </ul>
    </div>
  {/if}

  {#if connectGuide}
    <div class="mt-4 border-t border-border/60 pt-4">
      <ConnectDevicesGuide {...connectGuide} />
    </div>
  {/if}
</KfCardShell>
