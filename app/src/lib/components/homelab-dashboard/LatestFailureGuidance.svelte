<script lang="ts">
  import GuidancePanel from "#lib/components/hub/GuidancePanel.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import type { ServerOutcome } from "#lib/support/server-outcome.js";
  import type { DashboardFailure, FailedCleanupAction } from "./types.js";

  interface Props {
    surface: string;
    latestFailureOutcome: ServerOutcome | null;
    latestFailure: DashboardFailure | null | undefined;
    homelabId: string | undefined;
    homelabTitle: string;
    failedCleanupAction: FailedCleanupAction | null;
    deletionRetriesByItself: boolean;
    cleaningCustodyLeaseId: string | null;
    retryingOperations: boolean;
    onRetryDestroyCleanup: () => void;
    onRetryOperations: () => void;
  }

  let {
    surface,
    latestFailureOutcome,
    latestFailure,
    homelabId,
    homelabTitle,
    failedCleanupAction,
    deletionRetriesByItself,
    cleaningCustodyLeaseId,
    retryingOperations,
    onRetryDestroyCleanup,
    onRetryOperations,
  }: Props = $props();
</script>

{#if latestFailureOutcome}
  {#if failedCleanupAction && !deletionRetriesByItself && ["destroy", "decommission"].includes(latestFailure?.type?.toLowerCase() ?? "")}
    <Button
      variant="destructive"
      size="sm"
      class="mb-2"
      testId="retry-destroy-cleanup"
      onclick={onRetryDestroyCleanup}
      disabled={cleaningCustodyLeaseId !== null}
    >
      {failedCleanupAction.action === "resolve_custody"
        ? tr("ui.homelabDashboardPage.resolveExactRecord")
        : tr("ui.homelabDashboardPage.retryExactCleanup")}
    </Button>
  {/if}
  <GuidancePanel
    outcome={latestFailureOutcome}
    {surface}
    resourceId={latestFailure?.kit_deployment_id || homelabId}
    resourceName={latestFailure?.kit_deployment_name || homelabTitle}
    onRetry={onRetryOperations}
    retrying={retryingOperations}
    compact
  />
  {#if latestFailure?.error || latestFailure?.message}
    <details class="mt-2 text-xs text-muted-foreground">
      <summary class="cursor-pointer select-none">
        {tr("errorCallout.details")}
      </summary>
      <p class="mt-1 font-mono break-words">
        {latestFailure.error || latestFailure.message}
      </p>
    </details>
  {/if}
{/if}
