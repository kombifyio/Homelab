<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import GuardBadge from "#lib/components/guard/GuardBadge.svelte";
  import GuardBindingRepair from "#lib/components/guard/GuardBindingRepair.svelte";
  import ServerHomeCard from "#lib/components/server-home/ServerHomeCard.svelte";
  import PrivilegedRouteDecision from "#lib/components/stackkit/PrivilegedRouteDecision.svelte";
  import SavedSetupDecision from "#lib/components/stackkit/SavedSetupDecision.svelte";
  import { serverRoleName } from "#lib/dashboard/homelab-model.js";
  import { stateLabel, tr } from "#lib/i18n.svelte.js";
  import { formatMetric } from "#lib/server-card-adapter.js";
  import {
    EntityActionMenu,
    type EntityAction,
  } from "@kombiverselabs/ui/entity";
  import { Gauge, HardDrive, ListChecks, Server } from "@lucide/svelte";
  import {
    formatStatus,
    serverOSLabel,
    statusKind,
  } from "./server-detail-helpers.js";

  interface Props {
    stackId: string | undefined;
    serverId: string | undefined;
    details: StackServerDetailsPayload;
    canonicalServer: CanonicalServer | null;
    bindingRepair: boolean;
    settingsRefused: boolean;
    managedLeaseId: string;
    serverMenuActions: EntityAction[];
    onChanged: () => void;
  }

  let {
    stackId,
    serverId,
    details,
    canonicalServer,
    bindingRepair,
    settingsRefused,
    managedLeaseId,
    serverMenuActions,
    onChanged,
  }: Props = $props();
</script>

<header data-kx="plate" class="mb-6 p-5">
  <div
    class="flex flex-col gap-4 md:flex-row md:items-start md:justify-between"
  >
    <div class="min-w-0">
      <div class="mb-2 flex flex-wrap items-center gap-2">
        <span
          data-kx="status"
          data-status={bindingRepair
            ? "warn"
            : statusKind(details.server.health.state)}
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
        >
          {bindingRepair
            ? tr("guard.repair.title")
            : formatStatus(details.server.health.state)}
        </span>
        <span
          data-kx="tag"
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
          >{serverRoleName(details.server.role)}</span
        >
        <span
          data-kx="tag"
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
        >
          {stateLabel(details.server.assignment)}
        </span>
        <GuardBadge
          {settingsRefused}
          server={canonicalServer}
          capabilities={details.server.capabilities}
        />
      </div>
      <div class="flex items-center justify-between gap-2">
        <h1 class="min-w-0 truncate text-2xl font-semibold text-foreground">
          {details.server.hostname}
        </h1>
        <div class="shrink-0" data-testid="server-actions-menu">
          <EntityActionMenu
            actions={serverMenuActions}
            label={tr("ui.stacksIdServersServerId.moreActions", {
              name: details.server.hostname || serverId || "",
            })}
            size={40}
          />
        </div>
      </div>
      <p class="mt-1 text-sm text-muted-foreground">
        {serverOSLabel(details)}
        - {details.server.ip || tr("serverPage.noIp")}
      </p>
      {#if canonicalServer?.health.reason_code === "application_down"}
        <a
          class="mt-2 inline-block text-sm text-foreground underline underline-offset-4"
          href="/services"
          data-testid="server-application-down"
          >{tr("ui.serverDetail.applicationDown")}</a
        >
      {/if}
    </div>
  </div>
</header>

{#if bindingRepair && canonicalServer}
  <div class="mb-6">
    <GuardBindingRepair serverId={canonicalServer.id} />
  </div>
{/if}

{#if settingsRefused}
  <div class="mb-6">
    <PrivilegedRouteDecision
      stackId={stackId || ""}
      stackName={details.stack.name}
      stackStatus={details.stack.status || details.stack.state || ""}
      leaseId={managedLeaseId}
      decision={details.privileged_route_decision}
      {onChanged}
    />
  </div>
{/if}

{#if details.saved_setup_decision}
  <div class="mb-6">
    <SavedSetupDecision
      stackId={stackId || ""}
      decision={details.saved_setup_decision}
      {onChanged}
    />
  </div>
{/if}

{#if canonicalServer?.home}
  <div class="mb-6">
    <ServerHomeCard server={canonicalServer} {onChanged} />
  </div>
{/if}

<div class="mb-6 grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
  <div data-kx="plate" class="p-4">
    <div class="mb-3 flex items-center justify-between">
      <span class="text-sm text-muted-foreground">CPU</span>
      <Gauge class="h-4 w-4 text-primary" />
    </div>
    <p class="text-2xl font-semibold text-foreground">
      {formatMetric(details.health.cpu_percent)}
    </p>
  </div>
  <div data-kx="plate" class="p-4">
    <div class="mb-3 flex items-center justify-between">
      <span class="text-sm text-muted-foreground"
        >{tr("ui.stacksIdServersServerId.memory")}</span
      >
      <Server class="h-4 w-4 text-success" />
    </div>
    <p class="text-2xl font-semibold text-foreground">
      {formatMetric(details.health.memory_percent)}
    </p>
  </div>
  <div data-kx="plate" class="p-4">
    <div class="mb-3 flex items-center justify-between">
      <span class="text-sm text-muted-foreground"
        >{tr("ui.stacksIdServersServerId.disk")}</span
      >
      <HardDrive class="h-4 w-4 text-info" />
    </div>
    <p class="text-2xl font-semibold text-foreground">
      {formatMetric(details.health.disk_percent)}
    </p>
  </div>
  <div data-kx="plate" class="p-4">
    <div class="mb-3 flex items-center justify-between">
      <span class="text-sm text-muted-foreground"
        >{tr("ui.stacksIdServersServerId.preChecks")}</span
      >
      <ListChecks class="h-4 w-4 text-warning" />
    </div>
    <p class="text-2xl font-semibold text-foreground">
      {details.checks.length}
    </p>
  </div>
</div>
