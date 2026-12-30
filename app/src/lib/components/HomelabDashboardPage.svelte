<script lang="ts">
  import { goto } from "$app/navigation";
  import { isModernDeployment } from "#lib/api/stacks.js";
  import ApplicationDetailSheet from "#lib/components/dashboard/ApplicationDetailSheet.svelte";
  import CompleteDashboard from "#lib/components/dashboard/CompleteDashboard.svelte";
  import CustodyLeasesPanel from "#lib/components/dashboard/CustodyLeasesPanel.svelte";
  import NodeActions from "#lib/components/dashboard/NodeActions.svelte";
  import StrataDashboard from "#lib/components/dashboard/StrataDashboard.svelte";
  import HomeRestore from "#lib/components/home-restore/HomeRestore.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { wizardRunTitleKey } from "#lib/components/WizardRunBanner.svelte";
  import { serviceState, type NodeView } from "#lib/dashboard/homelab-model.js";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { isManagedRuntimeServer } from "#lib/managed-runtime-server.js";
  import { usePageBanner } from "#lib/stores/pageBanner.svelte.js";
  import { stackIdentity } from "#lib/stores/stackIdentity.js";
  import { useViewContextOverlay } from "#lib/stores/viewContext.svelte.js";
  import { Play, Plus, RefreshCw } from "@lucide/svelte";
  import { HomelabDashboardController } from "./homelab-dashboard/controller.svelte.js";
  import DashboardKpiStrip from "./homelab-dashboard/DashboardKpiStrip.svelte";
  import DashboardLinkStatus from "./homelab-dashboard/DashboardLinkStatus.svelte";
  import DashboardStatusBanners from "./homelab-dashboard/DashboardStatusBanners.svelte";
  import EmptyHomelabStart from "./homelab-dashboard/EmptyHomelabStart.svelte";
  import HomelabDashboardHeader from "./homelab-dashboard/HomelabDashboardHeader.svelte";
  import LatestFailureGuidance from "./homelab-dashboard/LatestFailureGuidance.svelte";
  import ListMessageDetail from "./homelab-dashboard/ListMessageDetail.svelte";
  import NodeMessageDetail from "./homelab-dashboard/NodeMessageDetail.svelte";
  import {
    canReconnectManagedRuntime,
    isSameServer,
  } from "./homelab-dashboard/operations.js";
  import PartialRolloutPanel from "./homelab-dashboard/PartialRolloutPanel.svelte";
  import ReconnectOutcomeBanner from "./homelab-dashboard/ReconnectOutcomeBanner.svelte";

  const dashboard = new HomelabDashboardController({
    getStackIdentity: () => $stackIdentity,
    getWizardRunTitleKey: wizardRunTitleKey,
  });

  usePageBanner(() => ({
    title: dashboard.homelabTitle,
    action:
      dashboard.deployments.length > 0 &&
      dashboard.homelabResolved &&
      !dashboard.restoreLeads
        ? {
            label: tr("ui.homelab.newNode"),
            icon: Plus,
            onSelect: () => void goto(dashboard.addServerHref()),
            testId: "add-server-button",
            anchor: "homelab-add-server",
          }
        : undefined,
  }));

  useViewContextOverlay(() => dashboard.viewContext);
</script>

<!-- Desktop keeps the header and KPI strip in view; each inventory list
     owns its overflow. Narrow screens keep one normal page scroll. -->
<div
  class="mx-auto max-w-[90rem] p-4 md:p-6 {dashboard.hasServerInventory &&
  dashboard.operations
    ? `flex flex-col lg:h-full lg:min-h-0 lg:py-4 ${dashboard.showStrata ? 'lg:overflow-y-auto' : 'lg:overflow-hidden'}`
    : ''}"
  data-testid="stacks-dashboard"
>
  {#snippet headerActions()}
    <!-- The overview offers one action of its own: another server. Use-case
         changes live on Apps and on each server, transfer in the homelab
         settings, review + start in the rollout notice, and a retry only
         where loading failed or the data is stale. -->
    {#if dashboard.deployments.length > 0 && dashboard.homelabResolved && !dashboard.bannerHosted && !dashboard.restoreLeads}
      <div
        class="flex flex-wrap items-center gap-2"
        data-testid="stack-action-bar"
      >
        <Button
          variant="primary"
          testId="add-server-button"
          anchor="homelab-add-server"
          onclick={() => goto(dashboard.addServerHref())}
        >
          <Plus class="h-4 w-4" />
          {tr("ui.homelab.newNode")}
        </Button>
      </div>
    {/if}
  {/snippet}

  {#snippet reviewStartButton()}
    <Button
      variant="primary"
      size="sm"
      testId="review-start-button"
      onclick={() =>
        dashboard.startRollout(dashboard.reviewStartDeployment?.id)}
      disabled={!dashboard.reviewStartDeployment || dashboard.rolloutLoading}
    >
      <Play class="h-4 w-4" />
      {dashboard.rolloutLoading
        ? tr("ui.homelabDashboardPage.starting")
        : tr("ui.homelabDashboardPage.reviewStart")}
    </Button>
  {/snippet}

  {#snippet retryButton()}
    <Button
      variant="secondary"
      size="sm"
      testId="dashboard-refresh-button"
      onclick={() => void dashboard.load()}
      disabled={dashboard.loading}
    >
      <RefreshCw class="h-4 w-4 {dashboard.loading ? 'animate-spin' : ''}" />
      {dashboard.loading
        ? tr("errorCallout.retrying")
        : tr("errorCallout.retry")}
    </Button>
  {/snippet}

  {#snippet nodeMessageDetail(node: NodeView, message: NodeMessage)}
    <NodeMessageDetail
      {node}
      {message}
      wizardRunNotice={dashboard.wizardRunNotice}
      wizardRunNodeKey={dashboard.wizardRunNodeKey}
      operations={dashboard.operations}
      rolloutStep={dashboard.rolloutStep}
      latestFailureOutcome={dashboard.latestFailureOutcome}
      homelabId={dashboard.homelab?.homelab?.id}
      homelabTitle={dashboard.homelabTitle}
      failedCleanupAction={dashboard.failedCleanupAction}
      deletionRetriesByItself={dashboard.deletionRetriesByItself}
      cleaningCustodyLeaseId={dashboard.cleaningCustodyLeaseId}
      retryingOperations={dashboard.retryingOperations}
      reconnectingLeaseId={dashboard.reconnectingLeaseId}
      onRefreshWizardRun={dashboard.refreshWizardRun}
      onLoad={() => void dashboard.load()}
      onRetryDestroyCleanup={dashboard.retryDestroyCleanup}
      onRetryOperations={dashboard.retryOperations}
      onReconnectManagedRuntime={dashboard.reconnectManagedRuntime}
    />
  {/snippet}

  {#snippet nodeControls(node: NodeView)}
    <NodeActions
      {node}
      operationsEvidenceFresh={dashboard.operationsEvidenceFresh}
      assigning={Boolean(
        node.server && dashboard.assigningWorkerId === node.server.id,
      )}
      reconnecting={Boolean(
        node.server?.lease_id &&
        dashboard.reconnectingLeaseId === node.server.lease_id,
      )}
      canRollout={dashboard.canRollout}
      rolloutLoading={dashboard.rolloutLoading}
      retryLabel={node.server &&
      node.server.assignment === "stack" &&
      dashboard.failureRetryLabel &&
      isSameServer(dashboard.failureServer, node.server)
        ? dashboard.failureRetryLabel
        : undefined}
      broughtAlongRetry={Boolean(
        node.server &&
        node.server.assignment === "stack" &&
        !isManagedRuntimeServer(node.server) &&
        dashboard.failureRetryLabel &&
        isSameServer(dashboard.failureServer, node.server) &&
        dashboard.deployments.some(
          (deployment) =>
            deployment.id === node.server?.kit_deployment_id &&
            isModernDeployment(deployment),
        ),
      )}
      retrying={dashboard.retryingOperations}
      canReconnect={node.server
        ? canReconnectManagedRuntime(node.server)
        : false}
      onAssign={dashboard.singleDeployment &&
      node.server?.assignment === "unassigned"
        ? () =>
            dashboard.assignWorkerToDeployment(
              dashboard.singleDeployment!.id,
              node.server!.id,
            )
        : undefined}
      onDeploy={node.server?.assignment === "stack"
        ? () => dashboard.startRollout(node.server!.kit_deployment_id)
        : undefined}
      onRetry={dashboard.retryOperations}
      onReconnect={() =>
        node.server?.lease_id &&
        dashboard.reconnectManagedRuntime(node.server.lease_id)}
      onOpenDetails={() => goto(dashboard.nodeHref(node))}
    />
  {/snippet}

  {#if !dashboard.showStrata && !dashboard.bannerHosted}
    <HomelabDashboardHeader
      hasServerInventory={dashboard.hasServerInventory}
      identity={$stackIdentity}
      homelabTitle={dashboard.homelabTitle}
      actions={headerActions}
    />
  {/if}

  <DashboardLinkStatus
    linkLines={dashboard.linkLines}
    confirmStarting={dashboard.confirmStarting}
    confirmError={dashboard.confirmError}
    onConfirmAtHome={dashboard.startConfirmAtHome}
  />

  <!-- Under the title only what no server card can hold: a rollout or a
       failure without a server. The overview figures come next
       (stack-kpi-strip), then the server rows. -->
  {#if dashboard.restorableDeployments.length > 0}
    <!-- Takes no room while the server of every home answers. -->
    <div class="shrink-0 space-y-3 has-[section]:mb-4">
      {#each dashboard.restorableDeployments as deployment (deployment.id)}
        <HomeRestore
          stackId={deployment.id}
          name={dashboard.deployments.length > 1
            ? dashboard.deploymentName(deployment.id)
            : ""}
          serverGone={dashboard.canonicalInventoryAuthoritative &&
            !dashboard.canonicalServers.some(
              (server) => server.kit_deployment_id === deployment.id,
            )}
          asked={deployment.id === dashboard.askedRestoreId}
          onState={(state) => dashboard.setRestoreState(deployment.id, state)}
          onChanged={dashboard.refreshDashboardContext}
        >
          {#snippet failureHelp()}
            <LatestFailureGuidance
              surface="stacks.hub"
              latestFailureOutcome={dashboard.latestFailureOutcome}
              latestFailure={dashboard.operations?.latestFailure}
              homelabId={dashboard.homelab?.homelab?.id}
              homelabTitle={dashboard.homelabTitle}
              failedCleanupAction={dashboard.failedCleanupAction}
              deletionRetriesByItself={dashboard.deletionRetriesByItself}
              cleaningCustodyLeaseId={dashboard.cleaningCustodyLeaseId}
              retryingOperations={dashboard.retryingOperations}
              onRetryDestroyCleanup={dashboard.retryDestroyCleanup}
              onRetryOperations={dashboard.retryOperations}
            />
          {/snippet}
        </HomeRestore>
      {/each}
    </div>
  {/if}

  <DashboardStatusBanners
    deploymentsCount={dashboard.deployments.length}
    operations={dashboard.operations}
    operationsError={dashboard.operationsError}
    hasServerInventory={dashboard.hasServerInventory}
    restoreCoversRollout={dashboard.restoreCoversRollout}
    showRuntimeProgress={dashboard.showRuntimeProgress}
    runtimeJobServer={dashboard.runtimeJobServer}
    rolloutStep={dashboard.rolloutStep}
    showLatestFailurePanel={dashboard.showLatestFailurePanel}
    latestFailureOutcome={dashboard.latestFailureOutcome}
    latestFailureSummary={dashboard.latestFailureSummary}
    failureServer={dashboard.failureServer}
    homelabId={dashboard.homelab?.homelab?.id}
    homelabTitle={dashboard.homelabTitle}
    failedCleanupAction={dashboard.failedCleanupAction}
    deletionRetriesByItself={dashboard.deletionRetriesByItself}
    cleaningCustodyLeaseId={dashboard.cleaningCustodyLeaseId}
    retryingOperations={dashboard.retryingOperations}
    wizardRunNotice={dashboard.wizardRunNotice}
    wizardRunTopNotice={dashboard.wizardRunTopNotice}
    passkeySetupHref={dashboard.people.passkeySetupHref}
    sessionRenewalRequired={dashboard.sessionRenewalRequired}
    sessionRenewalBodyKey={dashboard.sessionRenewalBodyKey}
    error={dashboard.error}
    dataStale={dashboard.dataStale}
    completeListShown={dashboard.completeListShown}
    loading={dashboard.loading}
    loadRetrySeconds={dashboard.loadRetrySeconds}
    operationsUnavailableOutcome={dashboard.operationsUnavailableOutcome}
    homelabResolved={dashboard.homelabResolved}
    onLoad={() => void dashboard.load()}
    onRefreshWizardRun={dashboard.refreshWizardRun}
    onRetryDestroyCleanup={dashboard.retryDestroyCleanup}
    onRetryOperations={dashboard.retryOperations}
  />

  {#if dashboard.deployments.length > 0 && dashboard.operations}
    <section
      class={dashboard.hasServerInventory
        ? "flex flex-1 flex-col gap-3 lg:min-h-0"
        : "mb-8 space-y-6"}
      data-testid="stack-operations-dashboard"
      aria-label={tr("ui.homelab.operations")}
    >
      {#if dashboard.operationsFromCache && !dashboard.operationsError && !dashboard.completeListShown}
        <!-- The cached snapshot is on screen so the dashboard is readable at
             once. Say plainly that it is not yet reconfirmed, because the
             mutation controls are disabled for exactly that reason. -->
        <p
          class="text-sm text-muted-foreground"
          data-testid="operations-evidence-reconfirming"
          role="status"
        >
          {tr("ui.homelab.reconfirming")}
        </p>
      {/if}

      {#if dashboard.operationsError && !dashboard.completeListShown}
        <ErrorCallout
          tone="warning"
          testId="operations-evidence-stale"
          title={tr("ui.homelab.evidenceStale")}
          message={tr("ui.homelab.evidenceStaleBody")}
          details={dashboard.operationsError}
          onRetry={() => void dashboard.load()}
          retrying={dashboard.loading}
        />
      {/if}

      {#if dashboard.reviewStartDeployment && !dashboard.completeListShown}
        <section
          class="rounded-lg border border-primary/40 bg-primary/10 p-4"
          data-testid="stackkit-rollout-guidance"
          role="status"
        >
          <p class="font-medium text-foreground">
            {tr("ui.homelab.nodeConnected")}
          </p>
          <p class="mt-1 text-sm text-muted-foreground">
            {tr("ui.homelab.reviewHint")}
          </p>
          <div class="mt-3">{@render reviewStartButton()}</div>
        </section>
      {/if}

      <!-- Review/waiting guidance can sit under the title. A failed job must
           not: that belongs in history and on the Node or service card. -->
      {#if !dashboard.showStrata && dashboard.showHomepageReadinessLine && !dashboard.restoreCoversRollout && (dashboard.homepageReadinessText || !dashboard.hasServerInventory)}
        <div
          class="flex min-w-0 flex-wrap items-center gap-2 text-sm"
          data-testid="stack-readiness-line"
        >
          {#if dashboard.homepageReadinessText}
            <span class="text-muted-foreground"
              >{dashboard.homepageReadinessText}</span
            >
          {:else}
            <span class="text-muted-foreground">
              {tr("ui.homelab.noInventory")}
            </span>
          {/if}
        </div>
      {/if}

      {#if dashboard.hasServerInventory}
        {#if dashboard.showStrata}
          <StrataDashboard
            title={dashboard.homelabTitle}
            identity={$stackIdentity}
            nodes={dashboard.nodeViews}
            facts={dashboard.strataFacts}
            stats={{
              apps: dashboard.dashboardServiceCount,
              appsNote: dashboard.showRuntimeProgress
                ? tr("dashboard.apps.rollingOut")
                : dashboard.dashboardRunningServiceCount > 0 ||
                    dashboard.canonicalServices.some(
                      (service) => serviceState(service).label,
                    )
                  ? tr("dashboard.apps.running", {
                      count: dashboard.dashboardRunningServiceCount,
                    })
                  : tr("dashboard.apps.noHealth"),
              alerts: dashboard.operations.kpis.active_alerts,
              connected: dashboard.dashboardConnectedServerCount,
            }}
            rollout={dashboard.strataRollout}
            quickActions={dashboard.strataQuickActions}
            deploymentName={dashboard.deploymentName}
            nodeHref={dashboard.nodeHref}
            onOpenService={dashboard.serviceSheet.open}
            people={dashboard.people.peopleState}
            devices={dashboard.people.devicesState}
            nodeMessages={(node) =>
              dashboard.nodeMessages(node).filter(
                (message) =>
                  message.kind === "wizard-run" ||
                  // A stopped change of a Modern Homelab blocks every other
                  // change until it is restarted here.
                  (message.kind === "latest-failure" &&
                    Boolean(dashboard.failureRetryLabel) &&
                    node.server?.assignment === "stack" &&
                    dashboard.deployments.some(
                      (deployment) =>
                        deployment.id === node.server?.kit_deployment_id &&
                        isModernDeployment(deployment),
                    )),
              )}
          >
            {#snippet actions()}
              {@render headerActions()}
            {/snippet}
            {#snippet nodeMessageDetails(node, message)}
              {@render nodeMessageDetail(node, message)}
            {/snippet}
          </StrataDashboard>
        {:else}
          <DashboardKpiStrip
            dashboardServerCount={dashboard.dashboardServerCount}
            dashboardConnectedServerCount={dashboard.dashboardConnectedServerCount}
            dashboardHealthyServerCount={dashboard.dashboardHealthyServerCount}
            dashboardRunningServiceCount={dashboard.dashboardRunningServiceCount}
            dashboardServiceCount={dashboard.dashboardServiceCount}
            devicesState={dashboard.people.devicesState}
            activeAlerts={dashboard.operations.kpis.active_alerts}
            monitoringStatus={dashboard.operations.monitoring.status}
          />
          <CompleteDashboard
            nodes={dashboard.nodeViews}
            deploymentName={dashboard.deploymentName}
            nodeHref={dashboard.nodeHref}
            onOpenService={dashboard.serviceSheet.open}
            people={dashboard.people.peopleState}
            devices={dashboard.people.devicesState}
            canonicalInventoryUnavailable={dashboard.canonicalInventoryUnavailable}
            nodeMessages={dashboard.nodeMessages}
            listMessages={dashboard.listMessages}
          >
            {#snippet nodeMessageDetails(node, message)}
              {@render nodeMessageDetail(node, message)}
            {/snippet}
            {#snippet nodeActions(node)}
              {@render nodeControls(node)}
            {/snippet}
            {#snippet listMessageDetails(message)}
              <ListMessageDetail
                {message}
                operationsError={dashboard.operationsError}
                operationsUnavailableOutcome={dashboard.operationsUnavailableOutcome}
                homelabId={dashboard.homelab?.homelab?.id}
                homelabTitle={dashboard.homelabTitle}
                retryingOperations={dashboard.retryingOperations}
                reconnectOutcome={dashboard.reconnectOutcome}
                decommissionError={dashboard.decommissionError}
                onRetryOperations={dashboard.retryOperations}
                {retryButton}
                {reviewStartButton}
              />
            {/snippet}
          </CompleteDashboard>
        {/if}
        {#if dashboard.showStrata}
          <ReconnectOutcomeBanner outcome={dashboard.reconnectOutcome} />
          {#if dashboard.decommissionError}
            <ErrorCallout class="mt-4" message={dashboard.decommissionError} />
          {/if}
        {/if}
      {/if}

      {#if dashboard.custodyLeases.length > 0 && !dashboard.restoreCoversRollout}
        <CustodyLeasesPanel
          custodyLeases={dashboard.custodyLeases}
          cleaningCustodyLeaseId={dashboard.cleaningCustodyLeaseId}
          resolvingCustodyLeaseId={dashboard.resolvingCustodyLeaseId}
          decommissionError={dashboard.decommissionError}
          decommissionCustodyLease={(leaseId) =>
            dashboard.decommissionCustodyLease(leaseId)}
          resolveCustodyLease={dashboard.resolveCustodyLease}
        />
      {/if}

      {#if dashboard.hasServerInventory && dashboard.dashboardServiceCount === 0}
        <!-- The counts live in the stats above; only an empty inventory says
             which source came back empty (owner direction 2026-09-26). -->
        <p
          class="shrink-0 pt-2 text-sm text-muted-foreground"
          data-testid="services-empty-reason"
        >
          {dashboard.servicesEmptyReason}
        </p>
      {/if}
    </section>
  {:else if dashboard.deployments.length > 0 && dashboard.operationsError}
    <PartialRolloutPanel
      operationsUnavailableOutcome={dashboard.operationsUnavailableOutcome}
      homelabId={dashboard.homelab?.homelab?.id}
      homelabTitle={dashboard.homelabTitle}
      retryingOperations={dashboard.retryingOperations}
      onRetryOperations={dashboard.retryOperations}
      singleDeployment={dashboard.singleDeployment}
      canRollout={dashboard.canRollout}
      rolloutLoading={dashboard.rolloutLoading}
      reconnectingLeaseId={dashboard.reconnectingLeaseId}
      reconnectOutcome={dashboard.reconnectOutcome}
      decommissionError={dashboard.decommissionError}
      onStartRollout={() => dashboard.startRollout()}
      onReconnectManagedRuntime={dashboard.reconnectManagedRuntime}
    />
  {/if}

  {#if !dashboard.loading && dashboard.homelabResolved && dashboard.deployments.length === 0}
    <EmptyHomelabStart />
  {/if}
</div>

{#if dashboard.serviceSheet.service}
  <ApplicationDetailSheet
    open
    onclose={dashboard.serviceSheet.close}
    service={dashboard.serviceSheet.service}
    members={dashboard.serviceSheet.members}
    nodeName={dashboard.serviceSheet.nodeName}
    tracker={dashboard.quickActions.tracker}
    actions={dashboard.quickActions.sheetActionsFor(
      dashboard.serviceSheet.members,
    )}
    bind:tab={dashboard.serviceSheet.tab}
  />
{/if}
