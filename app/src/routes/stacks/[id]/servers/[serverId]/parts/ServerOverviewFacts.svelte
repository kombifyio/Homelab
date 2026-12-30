<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import ServerAccessActions from "#lib/components/server-access/ServerAccessActions.svelte";
  import { preselectedOption } from "#lib/components/stackkit/PrivilegedRouteDecision.svelte";
  import StackKitOperatorPanel from "#lib/components/stackkit/StackKitOperatorPanel.svelte";
  import { formatDateTime, stateLabel, tr } from "#lib/i18n.svelte.js";
  import {
    Activity,
    CheckCircle2,
    ClipboardCheck,
    Server,
    ShieldCheck,
  } from "@lucide/svelte";
  import {
    formatStatus,
    safeEndpointHref,
    serverAddresses,
    stackKitName,
    stackKitVariant,
    statusKind,
    type PersistedAccessContext,
    type ServerActionLoading,
  } from "./server-detail-helpers.js";

  interface Props {
    stackId: string | undefined;
    serverId: string | undefined;
    details: StackServerDetailsPayload;
    canonicalServer: CanonicalServer | null;
    managedLeaseId: string;
    access: PersistedAccessContext;
    actionLoading: ServerActionLoading;
    onBusy: (busy: boolean) => void;
    onChanged: () => void;
  }

  let {
    stackId,
    serverId,
    details,
    canonicalServer,
    managedLeaseId,
    access,
    actionLoading,
    onBusy,
    onChanged,
  }: Props = $props();

  const addresses = $derived(serverAddresses(details));
</script>

<section class="grid gap-6 lg:grid-cols-2">
  <div data-kx="plate" class="p-5">
    <div class="mb-4 flex items-center gap-2">
      <ShieldCheck class="h-5 w-5 text-primary" />
      <h2 class="text-lg font-semibold text-foreground">
        {tr("ui.stacksCreatingCreationLease.access")}
      </h2>
    </div>
    <ServerAccessActions
      serverId={serverId || ""}
      serverName={details.server.hostname ||
        serverId ||
        tr("ui.servicesApplicationId.server")}
      unavailable={canonicalServer?.connection.state === "offline" ||
        canonicalServer?.connection.state === "revoked"}
      unavailableReason={canonicalServer
        ? tr("ui.serverDetail.connectionState", {
            state: formatStatus(canonicalServer.connection.state),
          })
        : tr("ui.stacksIdServersServerId.canonicalServerAccessIsNot")}
    />
    {#if managedLeaseId}
      <dl class="grid grid-cols-2 gap-3 text-sm">
        <div class="rounded-lg bg-muted/40 p-3">
          <dt class="text-muted-foreground">
            {tr("ui.stacksCreatingCreationLease.host")}
          </dt>
          <dd class="mt-1 break-all font-mono text-foreground">
            {access.host || stateLabel("pending")}
          </dd>
        </div>
        <div class="rounded-lg bg-muted/40 p-3">
          <dt class="text-muted-foreground">SSH</dt>
          <dd class="mt-1 font-mono text-foreground">
            {#if access.user && access.host}
              {access.user}@{access.host}:{access.port}
            {:else}
              {stateLabel("pending")}
            {/if}
          </dd>
        </div>
      </dl>
      <p class="mt-3 text-sm text-muted-foreground">
        {tr("ui.stacksIdServersServerId.managedRuntimeLeaseContext")}
      </p>
    {:else}
      <p class="text-sm text-muted-foreground">
        {tr("ui.stacksIdServersServerId.thisServerIsRegisteredThrough")}
      </p>
    {/if}
  </div>

  <div data-kx="plate" class="p-5">
    <div class="mb-4 flex items-center gap-2">
      <Server class="h-5 w-5 text-primary" />
      <h2 class="text-lg font-semibold text-foreground">
        {tr("ui.stacksIdServersServerId.metadata")}
      </h2>
    </div>
    <dl class="grid grid-cols-2 gap-3 text-sm">
      {#if canonicalServer}
        <!-- Two servers of one name are told apart by the ending of this id. -->
        <div class="rounded-lg bg-muted/40 p-3" data-testid="server-id">
          <dt class="text-muted-foreground">
            {tr("ui.stacksIdServersServerId.serverId")}
          </dt>
          <dd class="mt-1 break-all font-mono text-foreground">
            {canonicalServer.id}
          </dd>
        </div>
      {/if}
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">
          {tr("ui.stacksIdServersServerId.agentId")}
        </dt>
        <dd class="mt-1 break-all font-mono text-foreground">
          {details.server.agent_id}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">
          {tr("ui.stacksIdServersServerId.lastSeen")}
        </dt>
        <dd class="mt-1 text-foreground">
          {details.server.last_seen
            ? formatDateTime(details.server.last_seen)
            : stateLabel("unknown")}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">
          {tr("ui.stacksIdServersServerId.cpuCores")}
        </dt>
        <dd class="mt-1 text-foreground">
          {details.server.capabilities.cpu_cores || stateLabel("unknown")}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">RAM</dt>
        <dd class="mt-1 text-foreground">
          {details.server.capabilities.ram_mb
            ? `${details.server.capabilities.ram_mb} MB`
            : stateLabel("unknown")}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">Docker</dt>
        <dd class="mt-1 text-foreground">
          {details.server.capabilities.docker_version || stateLabel("unknown")}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">
          {tr("ui.stacksCreatingCreationLease.provider")}
        </dt>
        <dd class="mt-1 text-foreground">
          {details.server.capabilities.provider || stateLabel("unknown")}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">
          {tr("ui.stacksIdServersServerId.operatingSystem")}
        </dt>
        <dd class="mt-1 text-foreground">
          {details.server.os || stateLabel("unknown")}
          {details.server.os_version ? ` ${details.server.os_version}` : ""}
        </dd>
      </div>
      <div class="rounded-lg bg-muted/40 p-3">
        <dt class="text-muted-foreground">
          {tr("ui.stacksIdServersServerId.architecture")}
        </dt>
        <dd class="mt-1 text-foreground">
          {details.server.arch || stateLabel("unknown")}
        </dd>
      </div>
    </dl>
  </div>

  <StackKitOperatorPanel
    server={canonicalServer}
    stackId={stackId || ""}
    agentId={details.server.agent_id || ""}
    storedSpec={details.stack_spec}
    correctedSpec={preselectedOption(details.privileged_route_decision)
      ?.candidate_spec}
    disabled={actionLoading !== null}
    {onBusy}
    {onChanged}
  />

  <div data-kx="plate" class="p-5" data-testid="server-stackkit-details">
    <div class="mb-4 flex items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <ClipboardCheck class="h-5 w-5 text-primary" />
        <h2 class="text-lg font-semibold text-foreground">StackKit</h2>
      </div>
      {#if details.server.stackkit}
        <span
          data-kx="status"
          data-status={statusKind(details.server.stackkit.state)}
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
        >
          {formatStatus(details.server.stackkit.state)}
        </span>
      {/if}
    </div>
    {#if details.server.stackkit}
      <p class="font-medium text-foreground">{stackKitName(details)}</p>
      <p class="mt-1 text-sm text-muted-foreground">
        {stackKitVariant(details)}
      </p>
      <p class="mt-4 text-xs text-muted-foreground">
        {tr("ui.serverDetail.evidence", {
          sources: details.server.stackkit.sources.length
            ? details.server.stackkit.sources.join(", ")
            : tr("ui.serverDetail.sourceNotReported"),
        })}
      </p>
      {#if details.server.stackkit.state !== "observed"}
        <p
          class="mt-3 rounded-lg border border-warning/30 bg-warning/10 p-3 text-sm text-muted-foreground"
        >
          {tr("ui.stacksIdServersServerId.thisIsConfiguredStackkitIntent")}
        </p>
      {/if}
    {:else}
      <p class="text-sm text-muted-foreground">
        {tr("ui.stacksIdServersServerId.noStackkitDeploymentEvidenceHas")}
      </p>
    {/if}
  </div>

  <div data-kx="plate" class="p-5" data-testid="server-network-details">
    <div class="mb-4 flex items-center gap-2">
      <Server class="h-5 w-5 text-primary" />
      <h2 class="text-lg font-semibold text-foreground">
        {tr("ui.stacksIdServersServerId.addressesDomains")}
      </h2>
    </div>
    {#if addresses.length}
      <div class="space-y-2">
        {#each addresses as address (`${address.scope}:${address.address}`)}
          <div class="rounded-lg bg-muted/40 p-3 text-sm">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="break-all font-mono text-foreground">
                {address.address}
              </span>
              <span
                data-kx="tag"
                class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
              >
                {address.scope
                  ? stateLabel(address.scope)
                  : tr("network.address")}
              </span>
            </div>
            <p class="mt-1 text-xs text-muted-foreground">
              {address.provenance
                ? stateLabel(address.provenance)
                : tr("ui.time.notReported")}
            </p>
          </div>
        {/each}
      </div>
    {:else}
      <p class="text-sm text-muted-foreground">
        {tr("ui.stacksIdServersServerId.noHostAddressHasBeen")}
      </p>
    {/if}
    <div class="mt-4 flex flex-wrap gap-2" data-testid="server-domains">
      {#each details.server.domains || [] as domain (domain)}
        <span
          data-kx="tag"
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium break-all"
          >{domain}</span
        >
      {:else}
        <span class="text-sm text-muted-foreground">
          {tr("ui.stacksIdServersServerId.noServiceDomainsReported")}
        </span>
      {/each}
    </div>
  </div>

  <div
    data-kx="plate"
    class="p-5 lg:col-span-2"
    data-testid="server-service-endpoints"
  >
    <div class="mb-4 flex items-center gap-2">
      <Activity class="h-5 w-5 text-info" />
      <h2 class="text-lg font-semibold text-foreground">
        {tr("ui.stacksIdServersServerId.serviceEndpoints")}
      </h2>
    </div>
    {#if details.server.service_endpoints?.length}
      <div class="grid gap-3 md:grid-cols-2">
        {#each details.server.service_endpoints as endpoint (endpoint.url)}
          {@const href = safeEndpointHref(endpoint, details.services)}
          <div class="min-w-0 rounded-lg bg-muted/40 p-3 text-sm">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <p class="font-medium text-foreground">
                {endpoint.name ||
                  endpoint.service_key ||
                  tr("ui.services.service")}
              </p>
              <span
                data-kx="status"
                data-status={statusKind(endpoint.health || "unknown")}
                class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
              >
                {formatStatus(endpoint.health || "unknown")}
              </span>
            </div>
            {#if href}
              <a
                class="mt-2 block truncate font-mono text-primary underline-offset-4 hover:underline"
                {href}
                target="_blank"
                rel="noopener noreferrer"
                title={endpoint.url}
              >
                {endpoint.url}
              </a>
            {:else}
              <p class="mt-2 break-all font-mono text-muted-foreground">
                {endpoint.url}
              </p>
            {/if}
            <p class="mt-2 text-xs text-muted-foreground">
              {stateLabel(endpoint.visibility)} · {stateLabel(
                endpoint.provenance || endpoint.source,
              )}
            </p>
          </div>
        {/each}
      </div>
    {:else}
      <p class="text-sm text-muted-foreground">
        {tr("ui.stacksIdServersServerId.noObservedServiceEndpointsHave")}
      </p>
    {/if}
  </div>

  <div data-kx="plate" class="p-5">
    <div class="mb-4 flex items-center gap-2">
      <CheckCircle2 class="h-5 w-5 text-success" />
      <h2 class="text-lg font-semibold text-foreground">
        {tr("ui.services.health")}
      </h2>
    </div>
    <p class="text-sm text-muted-foreground">
      {tr("ui.serverDetail.healthSource", {
        source: details.health.source,
        backend: details.monitoring.queryBackend,
      })}
    </p>
    {#if details.health.notes?.length}
      <div class="mt-4 space-y-2">
        {#each details.health.notes as note (note)}
          <p class="rounded-lg bg-muted/40 p-3 text-sm text-muted-foreground">
            {note}
          </p>
        {/each}
      </div>
    {/if}
  </div>
</section>
