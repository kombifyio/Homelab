<script lang="ts">
  import { goto } from "$app/navigation";
  import GuidancePanel from "#lib/components/hub/GuidancePanel.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { statusLabel } from "#lib/server-card-adapter.js";
  import type { ServerOutcome } from "#lib/support/server-outcome.js";
  import { ServerCard } from "@kombiverselabs/ui/server";
  import { Play, RefreshCw } from "@lucide/svelte";
  import ReconnectOutcomeBanner from "./ReconnectOutcomeBanner.svelte";
  import {
    hasManagedRuntimeLease,
    managedRuntimeProviderLabel,
    managedRuntimeServerHref,
  } from "./operations.js";
  import type { ReconnectOutcome, StackDashboardItem } from "./types.js";

  interface Props {
    operationsUnavailableOutcome: ServerOutcome | null;
    homelabId: string | undefined;
    homelabTitle: string;
    retryingOperations: boolean;
    onRetryOperations: () => void;
    singleDeployment: StackDashboardItem | null;
    canRollout: boolean;
    rolloutLoading: boolean;
    reconnectingLeaseId: string | null;
    reconnectOutcome: ReconnectOutcome | null;
    decommissionError: string | null;
    onStartRollout: () => void;
    onReconnectManagedRuntime: (leaseId: string | undefined) => void;
  }

  let {
    operationsUnavailableOutcome,
    homelabId,
    homelabTitle,
    retryingOperations,
    onRetryOperations,
    singleDeployment,
    canRollout,
    rolloutLoading,
    reconnectingLeaseId,
    reconnectOutcome,
    decommissionError,
    onStartRollout,
    onReconnectManagedRuntime,
  }: Props = $props();
</script>

<div class="mb-6 space-y-4">
  {#if operationsUnavailableOutcome}
    <GuidancePanel
      outcome={operationsUnavailableOutcome}
      surface="stacks.hub"
      resourceId={homelabId}
      resourceName={homelabTitle}
      onRetry={onRetryOperations}
      retrying={retryingOperations}
    />
  {/if}

  {#if singleDeployment && hasManagedRuntimeLease(singleDeployment)}
    <section
      data-kx="plate"
      class="p-5"
      data-testid="partial-rollout-dashboard"
      aria-label={tr("ui.homelab.partialRollout")}
    >
      <div class="mb-4 flex items-start justify-between gap-3">
        <div>
          <p class="text-lg font-semibold text-foreground">
            {singleDeployment.name}
          </p>
          <p class="mt-1 text-sm text-muted-foreground">
            {tr(
              "ui.homelabDashboardPage.managedRuntimeLeaseAllocationMetadata",
            )}
          </p>
          <p
            class="mt-2 text-xs text-warning"
            data-testid="worker-connected-count"
          >
            {tr("ui.homelabDashboardPage.0VerifiedConnectedOperationsEvidence")}
          </p>
        </div>
        <span
          data-kx="status"
          data-status="warn"
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
          >{tr("ui.homelab.partialRolloutBadge")}</span
        >
      </div>

      <ServerCard
        data-testid="server-card"
        hostname={tr("ui.homelabDashboardPage.managedRuntime")}
        meta={[
          managedRuntimeProviderLabel(singleDeployment),
          tr("ui.homelabDashboardPage.managedRuntime"),
          singleDeployment.lease_id
            ? tr("dashboard.referenceId", { id: singleDeployment.lease_id })
            : "",
        ]
          .filter(Boolean)
          .join(" · ")}
        status="pending"
        statusLabel={statusLabel(singleDeployment.state || "pending")}
        address={singleDeployment.server_ip}
        detailsHref={singleDeployment.lease_id
          ? managedRuntimeServerHref(singleDeployment)
          : undefined}
      >
        {#snippet actions()}
          <div
            class="flex w-full flex-wrap items-center gap-2"
            data-testid="managed-runtime-action-row"
          >
            <Button
              variant="primary"
              size="sm"
              testId="deploy-stackkit-button"
              onclick={onStartRollout}
              disabled={!canRollout || rolloutLoading}
            >
              <Play class="h-4 w-4" />
              {rolloutLoading
                ? tr("ui.homelabDashboardPage.starting")
                : tr("ui.homelabDashboardPage.deployStackkit")}
            </Button>
            {#if singleDeployment.lease_id}
              <Button
                variant="secondary"
                size="sm"
                testId="open-server-details-link"
                onclick={() => goto(managedRuntimeServerHref(singleDeployment))}
              >
                {tr("ui.node.openDetails")}
              </Button>
              <Button
                variant="secondary"
                size="sm"
                testId="reconnect-server-button"
                onclick={() =>
                  onReconnectManagedRuntime(singleDeployment.lease_id)}
                disabled={reconnectingLeaseId === singleDeployment.lease_id}
              >
                <RefreshCw class="h-4 w-4" />
                {reconnectingLeaseId === singleDeployment.lease_id
                  ? tr("ui.homelabDashboardPage.reconnecting")
                  : tr("ui.homelabDashboardPage.reconnect")}
              </Button>
            {/if}
          </div>
        {/snippet}
      </ServerCard>
      <ReconnectOutcomeBanner outcome={reconnectOutcome} />
      {#if decommissionError}
        <ErrorCallout class="mt-4" message={decommissionError} />
      {/if}
    </section>
  {/if}
</div>
