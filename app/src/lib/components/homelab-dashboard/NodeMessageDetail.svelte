<script lang="ts">
  import type { ActiveWizardRun } from "#lib/api/wizardRuns.js";
  import GuidancePanel from "#lib/components/hub/GuidancePanel.svelte";
  import ServerHomeCard from "#lib/components/server-home/ServerHomeCard.svelte";
  import WizardRunBanner from "#lib/components/WizardRunBanner.svelte";
  import type { NodeView } from "#lib/dashboard/homelab-model.js";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { actionableServerOutcome } from "#lib/server-card-adapter.js";
  import type { ServerOutcome } from "#lib/support/server-outcome.js";
  import LatestFailureGuidance from "./LatestFailureGuidance.svelte";
  import { canReconnectManagedRuntime } from "./operations.js";
  import RuntimeProgressCard from "./RuntimeProgressCard.svelte";
  import type { DashboardOperations, FailedCleanupAction } from "./types.js";

  interface Props {
    node: NodeView;
    message: NodeMessage;
    wizardRunNotice: ActiveWizardRun | null;
    wizardRunNodeKey: string | null;
    operations: DashboardOperations | null;
    rolloutStep: string | null | undefined;
    latestFailureOutcome: ServerOutcome | null;
    homelabId: string | undefined;
    homelabTitle: string;
    failedCleanupAction: FailedCleanupAction | null;
    deletionRetriesByItself: boolean;
    cleaningCustodyLeaseId: string | null;
    retryingOperations: boolean;
    reconnectingLeaseId: string | null;
    onRefreshWizardRun: () => void;
    onLoad: () => void;
    onRetryDestroyCleanup: () => void;
    onRetryOperations: () => void;
    onReconnectManagedRuntime: (leaseId: string | undefined) => void;
  }

  let {
    node,
    message,
    wizardRunNotice,
    wizardRunNodeKey,
    operations,
    rolloutStep,
    latestFailureOutcome,
    homelabId,
    homelabTitle,
    failedCleanupAction,
    deletionRetriesByItself,
    cleaningCustodyLeaseId,
    retryingOperations,
    reconnectingLeaseId,
    onRefreshWizardRun,
    onLoad,
    onRetryDestroyCleanup,
    onRetryOperations,
    onReconnectManagedRuntime,
  }: Props = $props();
</script>

{#if message.kind === "wizard-run"}
  {#if wizardRunNotice && node.key === wizardRunNodeKey}
    <WizardRunBanner run={wizardRunNotice} onChanged={onRefreshWizardRun} />
  {/if}
{:else if message.kind === "rollout"}
  <RuntimeProgressCard {operations} {rolloutStep} />
{:else if message.kind === "latest-failure"}
  <LatestFailureGuidance
    surface="stacks.hub.server"
    {latestFailureOutcome}
    latestFailure={operations?.latestFailure}
    {homelabId}
    {homelabTitle}
    {failedCleanupAction}
    {deletionRetriesByItself}
    {cleaningCustodyLeaseId}
    {retryingOperations}
    {onRetryDestroyCleanup}
    {onRetryOperations}
  />
{:else if message.kind === "precheck"}
  <p class="text-sm text-foreground/90">{tr("ui.node.precheckFailed")}</p>
{:else if message.kind === "own-home" && node.canonical}
  <ServerHomeCard server={node.canonical} onChanged={onLoad} plain />
{:else if message.kind === "telemetry"}
  <p class="text-sm text-foreground/90">{tr("ui.node.noTelemetry")}</p>
{:else if message.kind === "outcome"}
  {@const outcome = actionableServerOutcome(node.server, node.canonical)}
  {#if outcome}
    <GuidancePanel
      {outcome}
      surface="stacks.hub.server"
      resourceId={node.canonical?.id || node.server?.id}
      resourceName={node.name}
      onRetry={node.server?.lease_id && canReconnectManagedRuntime(node.server)
        ? () =>
            node.server?.lease_id &&
            onReconnectManagedRuntime(node.server.lease_id)
        : undefined}
      retrying={Boolean(
        node.server?.lease_id && reconnectingLeaseId === node.server.lease_id,
      )}
      compact
    />
  {/if}
{/if}
