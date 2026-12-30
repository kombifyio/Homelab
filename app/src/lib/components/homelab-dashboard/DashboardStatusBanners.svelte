<script lang="ts">
  import type { ActiveWizardRun } from "#lib/api/wizardRuns.js";
  import FailureNotice from "#lib/components/dashboard/FailureNotice.svelte";
  import PasskeyMissingNotice from "#lib/components/dashboard/PasskeyMissingNotice.svelte";
  import GuidancePanel from "#lib/components/hub/GuidancePanel.svelte";
  import SessionRenewalPanel from "#lib/components/SessionRenewalPanel.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import WizardRunBanner from "#lib/components/WizardRunBanner.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import type { DashboardServer } from "#lib/server-card-adapter.js";
  import type { ServerOutcome } from "#lib/support/server-outcome.js";
  import LatestFailureGuidance from "./LatestFailureGuidance.svelte";
  import RuntimeProgressCard from "./RuntimeProgressCard.svelte";
  import type { DashboardOperations, FailedCleanupAction } from "./types.js";

  interface Props {
    deploymentsCount: number;
    operations: DashboardOperations | null;
    operationsError: string | null;
    hasServerInventory: boolean;
    restoreCoversRollout: boolean;
    showRuntimeProgress: boolean;
    runtimeJobServer: DashboardServer | null;
    rolloutStep: string | null | undefined;
    showLatestFailurePanel: boolean;
    latestFailureOutcome: ServerOutcome | null;
    latestFailureSummary: string;
    failureServer: DashboardServer | null;
    homelabId: string | undefined;
    homelabTitle: string;
    failedCleanupAction: FailedCleanupAction | null;
    deletionRetriesByItself: boolean;
    cleaningCustodyLeaseId: string | null;
    retryingOperations: boolean;
    wizardRunNotice: ActiveWizardRun | null;
    wizardRunTopNotice: boolean;
    passkeySetupHref: string | undefined;
    sessionRenewalRequired: boolean;
    sessionRenewalBodyKey: MessageKey | undefined;
    error: string | null;
    dataStale: boolean;
    completeListShown: boolean;
    loading: boolean;
    loadRetrySeconds: number | null;
    operationsUnavailableOutcome: ServerOutcome | null;
    homelabResolved: boolean;
    onLoad: () => void;
    onRefreshWizardRun: () => void;
    onRetryDestroyCleanup: () => void;
    onRetryOperations: () => void;
  }

  let {
    deploymentsCount,
    operations,
    operationsError,
    hasServerInventory,
    restoreCoversRollout,
    showRuntimeProgress,
    runtimeJobServer,
    rolloutStep,
    showLatestFailurePanel,
    latestFailureOutcome,
    latestFailureSummary,
    failureServer,
    homelabId,
    homelabTitle,
    failedCleanupAction,
    deletionRetriesByItself,
    cleaningCustodyLeaseId,
    retryingOperations,
    wizardRunNotice,
    wizardRunTopNotice,
    passkeySetupHref,
    sessionRenewalRequired,
    sessionRenewalBodyKey,
    error,
    dataStale,
    completeListShown,
    loading,
    loadRetrySeconds,
    operationsUnavailableOutcome,
    homelabResolved,
    onLoad,
    onRefreshWizardRun,
    onRetryDestroyCleanup,
    onRetryOperations,
  }: Props = $props();
</script>

{#if deploymentsCount > 0 && operations && !restoreCoversRollout && ((showRuntimeProgress && !runtimeJobServer) || (showLatestFailurePanel && latestFailureOutcome && !failureServer))}
  <div
    class="{hasServerInventory ? 'mb-3' : 'mb-6'} space-y-3"
    data-testid="homelab-health"
  >
    {#if showRuntimeProgress && !runtimeJobServer}
      <RuntimeProgressCard {operations} {rolloutStep} />
    {/if}
    {#if showLatestFailurePanel && latestFailureOutcome && !failureServer}
      <FailureNotice
        summary={latestFailureSummary}
        failureId={operations?.latestFailure?.job_id || latestFailureSummary}
        testId="latest-failure-notice"
      >
        {#snippet details()}
          <LatestFailureGuidance
            surface="stacks.hub"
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
        {/snippet}
      </FailureNotice>
    {/if}
  </div>
{/if}

{#if wizardRunNotice && wizardRunTopNotice}
  <div class="mb-6">
    <WizardRunBanner run={wizardRunNotice} onChanged={onRefreshWizardRun} />
  </div>
{/if}

{#if passkeySetupHref}
  <div class="mb-6"><PasskeyMissingNotice href={passkeySetupHref} /></div>
{/if}

{#if sessionRenewalRequired}
  <div class="mb-6">
    <SessionRenewalPanel bodyKey={sessionRenewalBodyKey} onRenewed={onLoad} />
  </div>
{:else if error}
  <div class="mb-6" data-testid="stacks-error-panel">
    <ErrorCallout
      title={tr("dashboard.error.title")}
      message={tr("dashboard.error.body")}
      details={error}
      onRetry={onLoad}
      retrying={loading}
      retryInSeconds={loadRetrySeconds}
    />
  </div>
{:else if dataStale && !completeListShown}
  <div class="mb-6" data-testid="stacks-stale-notice">
    <ErrorCallout
      tone="warning"
      message={tr("ui.homelabDashboardPage.lastVerifiedStateRetainedThe")}
      onRetry={onLoad}
      retrying={loading}
      retryInSeconds={loadRetrySeconds}
    />
  </div>
{/if}

{#if deploymentsCount > 0 && operationsUnavailableOutcome && !completeListShown}
  <div class="mb-6">
    <GuidancePanel
      outcome={operationsUnavailableOutcome}
      surface="stacks.hub"
      onRetry={onRetryOperations}
      retrying={retryingOperations}
    />
  </div>
{/if}

<!-- Two skeletons, not one, because the two sections arrive separately.
     The homelab one clears as soon as the homelab lands; only the operations
     area keeps waiting for the per-deployment reads behind it. -->
{#if loading && !homelabResolved}
  <section
    class="mb-8 space-y-4"
    data-testid="dashboard-loading-state"
    aria-label={tr("ui.homelab.loading")}
    aria-busy="true"
  >
    <LoadingNote label={tr("ui.homelab.loading")} />
  </section>
{/if}

{#if loading && homelabResolved && deploymentsCount > 0 && !operations && !operationsError}
  <section
    class="mb-8 space-y-4"
    data-testid="dashboard-operations-loading-state"
    aria-label={tr("ui.homelab.loadingOperations")}
    aria-busy="true"
  >
    <LoadingNote label={tr("ui.homelab.loadingOperations")} />
  </section>
{/if}
