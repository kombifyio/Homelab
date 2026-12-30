<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import GuardPanel from "#lib/components/guard/GuardPanel.svelte";
  import DriveHealth from "#lib/components/monitoring/DriveHealth.svelte";
  import ServerAvailabilityCard from "#lib/components/server-availability/ServerAvailabilityCard.svelte";
  import ServerLocationCard from "#lib/components/server-availability/ServerLocationCard.svelte";
  import CopyKey from "#lib/components/server-drives/CopyKey.svelte";
  import ServerDrives from "#lib/components/server-drives/ServerDrives.svelte";
  import ServerMaintenanceCard from "#lib/components/server-maintenance/ServerMaintenanceCard.svelte";
  import ServerNetworkCard from "#lib/components/server-network/ServerNetworkCard.svelte";
  import type { ServerActionLoading } from "./server-detail-helpers.js";

  interface Props {
    stackId: string | undefined;
    serverId: string | undefined;
    details: StackServerDetailsPayload;
    canonicalServer: CanonicalServer | null;
    driveRefreshKey: number;
    copyKeyServerId: string;
    modernCloudServer: boolean;
    canDetachSelfOwnedServer: boolean;
    settingsRefused: boolean;
    managedLeaseId: string;
    actionLoading: ServerActionLoading;
    lifecycleBusy: boolean;
    onChanged: () => void;
    onDetached: () => void;
  }

  let {
    stackId,
    serverId,
    details,
    canonicalServer,
    driveRefreshKey,
    copyKeyServerId,
    modernCloudServer,
    canDetachSelfOwnedServer,
    settingsRefused,
    managedLeaseId,
    actionLoading,
    lifecycleBusy,
    onChanged,
    onDetached,
  }: Props = $props();
</script>

<DriveHealth
  serverId={serverId || ""}
  refreshKey={driveRefreshKey}
  disconnected={canonicalServer?.connection.state === "offline" ||
    canonicalServer?.connection.state === "revoked"}
/>
<ServerDrives
  serverId={serverId || ""}
  stackId={stackId || ""}
  refreshKey={driveRefreshKey}
/>
<CopyKey
  stackId={stackId || ""}
  serverId={copyKeyServerId}
  cloud={modernCloudServer}
  refreshKey={driveRefreshKey}
/>
<GuardPanel
  server={canonicalServer}
  capabilities={details.server.capabilities}
  serverName={details.server.hostname}
  {stackId}
  agentId={details.server.agent_id}
  canDetach={canDetachSelfOwnedServer}
  {settingsRefused}
  {onChanged}
  {onDetached}
/>
<div class="mb-6">
  <ServerNetworkCard
    serverId={serverId || ""}
    unreachable={canonicalServer?.connection.state === "stale" ||
      canonicalServer?.connection.state === "offline"}
  />
</div>
{#if canonicalServer && !managedLeaseId && canonicalServer.offering !== "managed_vps" && canonicalServer.offering !== "substrate_vm"}
  <div class="mb-6">
    <ServerLocationCard
      serverId={canonicalServer.id}
      environmentClass={canonicalServer.environment_class}
      {onChanged}
    />
  </div>
{/if}
<div class="mb-6">
  <ServerAvailabilityCard serverId={serverId || ""} />
</div>
{#if canonicalServer}
  <div class="mb-6">
    {#key canonicalServer.id}
      <ServerMaintenanceCard
        serverId={canonicalServer.id}
        serverName={canonicalServer.name || details.server.hostname}
        allowedActions={canonicalServer.allowed_actions || []}
        disabled={actionLoading !== null || lifecycleBusy}
        {onChanged}
      />
    {/key}
  </div>
{/if}
