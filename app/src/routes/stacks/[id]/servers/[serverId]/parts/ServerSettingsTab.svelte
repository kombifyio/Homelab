<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import { parseGuardReadModel } from "#lib/api/guard.js";
  import type { StackServerDetailsPayload } from "#lib/api/stacks.js";
  import ManagedRuntimeRecreatePanel from "#lib/components/managed-runtime/ManagedRuntimeRecreatePanel.svelte";
  import ServerAgentActionsSetting from "#lib/components/server-access/ServerAgentActionsSetting.svelte";
  import ServerAgentLinkSetting from "#lib/components/server-access/ServerAgentLinkSetting.svelte";
  import ServerConnectorSetting from "#lib/components/server-access/ServerConnectorSetting.svelte";
  import ServerExecutionNodeSetting from "#lib/components/server-access/ServerExecutionNodeSetting.svelte";
  import ServerTerminalAccessSetting from "#lib/components/server-access/ServerTerminalAccessSetting.svelte";
  import ServerHomeReachSetting from "#lib/components/server-home/ServerHomeReachSetting.svelte";
  import AdditionalDomainsSetting from "#lib/components/server-home/AdditionalDomainsSetting.svelte";
  import ServerRecoverySetting from "#lib/components/server-maintenance/ServerRecoverySetting.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr, trParts } from "#lib/i18n.svelte.js";
  import { Settings2, Trash2 } from "@lucide/svelte";
  import type { ServerActionLoading } from "./server-detail-helpers.js";

  interface Props {
    stackId: string | undefined;
    serverId: string | undefined;
    details: StackServerDetailsPayload;
    canonicalServer: CanonicalServer | null;
    terminalSettingShown: boolean;
    managedLeaseId: string;
    hasLegacyOrUnboundCustody: boolean;
    canDetachSelfOwnedServer: boolean;
    isDecommissionedManagedRuntime: boolean;
    isManagedRuntimeCleanupStarted: boolean;
    actionLoading: ServerActionLoading;
    showCustodyResolutionConfirmation: boolean;
    showDecommissionConfirmation: boolean;
    showDetachConfirmation: boolean;
    onSetShowCustodyResolutionConfirmation: (show: boolean) => void;
    onSetShowDecommissionConfirmation: (show: boolean) => void;
    onSetShowDetachConfirmation: (show: boolean) => void;
    onResolveCustody: () => void;
    onDecommissionServer: () => void;
    onDetachServer: () => void;
    onChanged: () => void;
  }

  let {
    stackId,
    serverId,
    details,
    canonicalServer,
    terminalSettingShown,
    managedLeaseId,
    hasLegacyOrUnboundCustody,
    canDetachSelfOwnedServer,
    isDecommissionedManagedRuntime,
    isManagedRuntimeCleanupStarted,
    actionLoading,
    showCustodyResolutionConfirmation,
    showDecommissionConfirmation,
    showDetachConfirmation,
    onSetShowCustodyResolutionConfirmation,
    onSetShowDecommissionConfirmation,
    onSetShowDetachConfirmation,
    onResolveCustody,
    onDecommissionServer,
    onDetachServer,
    onChanged,
  }: Props = $props();

  const connector = $derived(parseGuardReadModel(canonicalServer).connector);
</script>

<section
  class="space-y-6"
  aria-labelledby="server-settings-heading"
  data-testid="server-settings-panel"
>
  <!-- Boxless heading block (operator direction 2026-08-19) -->
  <div>
    <div class="flex items-center gap-2">
      <Settings2 class="h-5 w-5 text-primary" />
      <h1
        id="server-settings-heading"
        class="text-lg font-semibold text-foreground"
      >
        {tr("ui.stacksIdServersServerId.serverSettings")}
      </h1>
    </div>
    <p class="mt-2 text-sm text-muted-foreground">
      {tr("ui.stacksIdServersServerId.manageSettingsThatAffectThis")}
    </p>
  </div>

  {#if serverId}
    <div>
      <ServerHomeReachSetting
        serverId={canonicalServer?.id || details.server.server_id || serverId}
        homelabName={details.stack.name || ""}
        {onChanged}
      />
      {#if stackId}
        <AdditionalDomainsSetting
          {stackId}
          serverId={canonicalServer?.id || details.server.server_id || serverId}
          leaseId={managedLeaseId ||
            canonicalServer?.provider?.lease_id ||
            details.server.lease_id ||
            ""}
          primaryDomainHint={canonicalServer?.capabilities?.home_names
            ?.domain ||
            canonicalServer?.reach?.kombify_me?.address ||
            details.server.domains?.[0] ||
            ""}
          {onChanged}
        />
      {/if}
      <ServerTerminalAccessSetting
        {serverId}
        factsShown={terminalSettingShown}
      />
      <!-- The switch is stored on the canonical server; the route can carry the agent's worker id. -->
      <ServerAgentActionsSetting
        serverId={canonicalServer?.id || details.server.server_id || serverId}
      />
      <ServerAgentLinkSetting
        serverId={canonicalServer?.id || details.server.server_id || serverId}
      />
      {#if canonicalServer && connector}
        <ServerConnectorSetting
          serverId={canonicalServer.id}
          serverName={canonicalServer.name}
          {connector}
        />
      {/if}
      <ServerExecutionNodeSetting
        serverId={canonicalServer?.id || details.server.server_id || serverId}
      />
      <ServerRecoverySetting
        serverId={canonicalServer?.id || details.server.server_id || serverId}
        {onChanged}
      />
    </div>
  {/if}

  {#if isManagedRuntimeCleanupStarted && managedLeaseId}
    <ManagedRuntimeRecreatePanel
      stackId={stackId || ""}
      leaseId={managedLeaseId}
      serverName={details.server.hostname}
    />
  {/if}

  <div
    class="rounded-lg border border-destructive/40 bg-destructive/5 p-5"
    data-testid="server-danger-zone"
  >
    <div class="flex items-start gap-3">
      <Trash2 class="mt-0.5 h-5 w-5 shrink-0 text-destructive" />
      <div class="min-w-0 flex-1">
        {#if managedLeaseId}
          {#if isManagedRuntimeCleanupStarted}
            <h2 class="text-lg font-semibold text-foreground">
              {isDecommissionedManagedRuntime
                ? tr(
                    "ui.stacksIdServersServerId.serverGenerationDecommissioned",
                  )
                : tr("ui.stacksIdServersServerId.serverCleanupInProgress")}
            </h2>
            <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
              {tr("ui.stacksIdServersServerId.theOldProviderGenerationCannot")}
            </p>
          {:else if hasLegacyOrUnboundCustody}
            <h2 class="text-lg font-semibold text-foreground">
              {tr("ui.stacksIdServersServerId.resolveStaleCustodyRecord")}
            </h2>
            <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
              {tr("ui.stacksIdServersServerId.thisServerIsALegacy")}
            </p>

            {#if showCustodyResolutionConfirmation}
              <div
                class="mt-4 rounded-lg border border-warning/40 bg-warning/10 p-4"
                data-testid="server-custody-resolution-confirmation"
              >
                <p class="text-sm font-medium text-foreground">
                  {tr("ui.serverDetail.confirmProviderRemoval", {
                    name: details.server.hostname,
                  })}
                </p>
                <p class="mt-1 text-sm text-muted-foreground">
                  {tr("ui.stacksIdServersServerId.thisOnlyArchivesTheStale")}
                </p>
                <div class="mt-4 flex flex-wrap gap-2">
                  <Button
                    variant="secondary"
                    testId="server-custody-resolution-confirm-button"
                    onclick={onResolveCustody}
                    disabled={actionLoading !== null}
                  >
                    <Trash2 class="h-4 w-4" />
                    {actionLoading === "resolve-custody"
                      ? tr("ui.custodyLeasesPanel.resolving")
                      : tr("ui.homelabDashboardPage.resolveRecord")}
                  </Button>
                  <Button
                    variant="secondary"
                    onclick={() =>
                      onSetShowCustodyResolutionConfirmation(false)}
                    disabled={actionLoading !== null}
                  >
                    {tr("ui.importExportModal.cancel")}
                  </Button>
                </div>
              </div>
            {:else}
              <Button
                variant="secondary"
                class="mt-4"
                testId="server-custody-resolution-button"
                onclick={() => onSetShowCustodyResolutionConfirmation(true)}
                disabled={actionLoading !== null}
              >
                <Trash2 class="h-4 w-4" />
                {tr("ui.stacksIdServersServerId.resolveStaleRecord")}
              </Button>
            {/if}
          {:else}
            <h2 class="text-lg font-semibold text-foreground">
              {tr("ui.stacksIdServersServerId.decommissionServer")}
            </h2>
            <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
              {trParts("ui.serverDetail.decommissionIntro")[0]}<strong
                class="font-medium text-foreground"
              >
                {details.server.hostname}
              </strong>{trParts("ui.serverDetail.decommissionIntro")[1]}
            </p>

            {#if showDecommissionConfirmation}
              <div
                class="mt-4 rounded-lg border border-destructive/40 bg-destructive/10 p-4"
                data-testid="server-decommission-confirmation"
              >
                <p class="text-sm font-medium text-foreground">
                  {tr("ui.serverDetail.confirmDecommissionFor", {
                    name: details.server.hostname,
                  })}
                </p>
                <p class="mt-1 text-sm text-muted-foreground">
                  {tr("ui.stacksIdServersServerId.servicesOnThisServerMay")}
                </p>
                <div class="mt-4 flex flex-wrap gap-2">
                  <Button
                    variant="destructive"
                    testId="server-decommission-confirm-button"
                    onclick={onDecommissionServer}
                    disabled={actionLoading !== null}
                  >
                    <Trash2 class="h-4 w-4" />
                    {actionLoading === "decommission"
                      ? tr("ui.custodyLeasesPanel.decommissioning")
                      : tr("ui.stacksIdServersServerId.confirmDecommission")}
                  </Button>
                  <Button
                    variant="secondary"
                    onclick={() => onSetShowDecommissionConfirmation(false)}
                    disabled={actionLoading !== null}
                  >
                    {tr("ui.importExportModal.cancel")}
                  </Button>
                </div>
              </div>
            {:else}
              <Button
                variant="destructive"
                class="mt-4"
                testId="server-decommission-button"
                onclick={() => onSetShowDecommissionConfirmation(true)}
                disabled={actionLoading !== null}
              >
                <Trash2 class="h-4 w-4" />
                {tr("ui.stacksIdServersServerId.decommissionServer")}
              </Button>
            {/if}
          {/if}
        {:else if canDetachSelfOwnedServer}
          <h2 class="text-lg font-semibold text-foreground">
            {tr("ui.stacksIdServersServerId.detachSelfOwnedServer")}
          </h2>
          <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
            {trParts("ui.serverDetail.detachIntro")[0]}<strong
              class="font-medium text-foreground"
            >
              {details.server.hostname}
            </strong>{trParts("ui.serverDetail.detachIntro")[1]}
          </p>

          {#if showDetachConfirmation}
            <div
              class="mt-4 rounded-lg border border-destructive/40 bg-destructive/10 p-4"
              data-testid="server-detach-confirmation"
            >
              <p class="text-sm font-medium text-foreground">
                {tr("ui.serverDetail.confirmDetachFor", {
                  name: details.server.hostname,
                })}
              </p>
              <p class="mt-1 text-sm text-muted-foreground">
                {tr("ui.stacksIdServersServerId.theAgentIdentityWillBe")}
              </p>
              <p class="mt-1 text-sm text-muted-foreground">
                {tr("guard.detach.ownAddress")}
              </p>
              <div class="mt-4 flex flex-wrap gap-2">
                <Button
                  variant="destructive"
                  testId="server-detach-confirm-button"
                  onclick={onDetachServer}
                  disabled={actionLoading !== null}
                >
                  <Trash2 class="h-4 w-4" />
                  {actionLoading === "detach"
                    ? tr("ui.stacksIdServersServerId.detaching")
                    : tr("ui.stacksIdServersServerId.confirmDetach")}
                </Button>
                <Button
                  variant="secondary"
                  onclick={() => onSetShowDetachConfirmation(false)}
                  disabled={actionLoading !== null}
                >
                  {tr("ui.importExportModal.cancel")}
                </Button>
              </div>
            </div>
          {:else}
            <Button
              variant="destructive"
              class="mt-4"
              testId="server-detach-button"
              onclick={() => onSetShowDetachConfirmation(true)}
              disabled={actionLoading !== null}
            >
              <Trash2 class="h-4 w-4" />
              {tr("ui.stacksIdServersServerId.detachServer")}
            </Button>
          {/if}
        {:else}
          <p class="mt-2 text-sm text-muted-foreground">
            {tr("ui.stacksIdServersServerId.thisServerHasNoManaged")}
          </p>
        {/if}
      </div>
    </div>
  </div>
</section>
