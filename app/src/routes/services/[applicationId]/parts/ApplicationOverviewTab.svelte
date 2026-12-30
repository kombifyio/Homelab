<script lang="ts">
  import type { ServiceRegistryPayload } from "#lib/api/registry.js";
  import type { ServerAccess } from "#lib/api/server-access.js";
  import type {
    ApplicationVersionOffer,
    CanonicalService,
    ServiceApplication,
  } from "#lib/api/services.js";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import OwnApplicationPanel from "#lib/components/inventory/OwnApplicationPanel.svelte";
  import { stateLabel, tr, trn } from "#lib/i18n.svelte.js";
  import {
    serviceCardLabels,
    serviceCardStatus,
    serviceCardStatusMessage,
    serviceCardUpdate,
    serviceCardUpdateClass,
    serviceCardVersion,
    serviceCardVersionNotice,
    updatingTo,
    serviceHealthLabel,
    serviceLockReason,
  } from "#lib/service-card-adapter.js";
  import type {
    buildConnectDevicesConfig,
    catalogDownloads,
    catalogLinks,
  } from "#lib/services/application-access.js";
  import {
    actionLabel,
    type applicationActionLines,
    type applicationCardActions,
  } from "#lib/services/application-actions.js";
  import {
    applicationLocked,
    type applicationOwnership,
    type applicationVersion,
  } from "#lib/services/application-card.js";
  import { incidentShown } from "#lib/services/adopted-incident.js";
  import type { applicationDatabases } from "#lib/services/database-move.js";
  import { ownApplicationComponents } from "#lib/services/own-application.js";
  import {
    actionFailed,
    actionState,
    isActionActive,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import {
    ServiceCard,
    type ServicePlacement,
  } from "@kombiverselabs/ui/service";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { BookOpen, Download, ExternalLink } from "@lucide/svelte";
  import ApplicationAdoptedIncident from "./ApplicationAdoptedIncident.svelte";
  import ApplicationAccessCard from "./ApplicationAccessCard.svelte";
  import ApplicationRuntimeFactsCard from "./ApplicationRuntimeFactsCard.svelte";
  import ApplicationVersionCard from "./ApplicationVersionCard.svelte";
  import type {
    AccessUrlEntry,
    TerminalTargetEntry,
  } from "./detail-helpers.js";

  interface Props {
    application: ServiceApplication;
    server?: ServiceRegistryPayload["servers"][number];
    stack?: ServiceRegistryPayload["kit_deployments"][number];
    logo: { domain: string; src?: string };
    version?: ReturnType<typeof applicationVersion>;
    ownVersion?: string;
    ownApplicationOnly: boolean;
    databases: ReturnType<typeof applicationDatabases>;
    placement: ServicePlacement;
    status: ReturnType<typeof serviceCardStatus>;
    ownership: ReturnType<typeof applicationOwnership>;
    lockedComponent?: CanonicalService;
    heroActions: ReturnType<typeof applicationCardActions>;
    repairNotice?: string;
    actionLines: ReturnType<typeof applicationActionLines>;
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
    keyLinks: ReturnType<typeof catalogLinks>;
    officialClients: ReturnType<typeof catalogDownloads>;
    tracker: ServiceActionTracker;
    versionUpdatable: (offer: ApplicationVersionOffer) => boolean;
    onRequestVersionUpdate: (offer: ApplicationVersionOffer) => void;
    onReloadQuietly: () => Promise<void>;
    onRestartComponent: (component: CanonicalService) => void;
    onUpdateComponent: (component: CanonicalService) => void;
  }

  let {
    application,
    server,
    stack,
    logo,
    version,
    ownVersion,
    ownApplicationOnly,
    databases,
    placement,
    status,
    ownership,
    lockedComponent,
    heroActions,
    repairNotice,
    actionLines,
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
    keyLinks,
    officialClients,
    tracker,
    versionUpdatable,
    onRequestVersionUpdate,
    onReloadQuietly,
    onRestartComponent,
    onUpdateComponent,
  }: Props = $props();
</script>

<div
  class="grid gap-6 xl:grid-cols-[minmax(0,1fr)_22rem]"
  data-testid="application-panel-overview"
>
  <div class="min-w-0 space-y-6">
    <BrandLogoScope domain={logo.domain}>
      <ServiceCard
        name={application.display_name}
        description={application.catalog?.summary ??
          trn("ui.services.componentsOn", application.components.length, {
            server: server?.name || application.server_id,
          })}
        address={application.access.address}
        addressUnavailableReason={application.access.address
          ? undefined
          : stateLabel(
              application.access.reason ||
                tr("ui.servicesApplicationId.noReachableAddressReported"),
            )}
        icon={BrandLogoIcon}
        logoSrc={logo.src}
        version={serviceCardVersion(version)}
        update={serviceCardUpdate(version)}
        class={serviceCardUpdateClass(version)}
        labels={serviceCardLabels()}
        {placement}
        {status}
        statusLabel={status === "pending" && updatingTo(version)
          ? undefined
          : stateLabel(application.status)}
        statusMessage={status === "error" ||
        heroActions.some((a) => a.id === "adopt")
          ? undefined
          : (serviceCardStatusMessage({ status: application.status }) ??
            serviceCardVersionNotice(version))}
        managementLabel={ownership === "managed"
          ? tr("ui.services.stacked")
          : ownership === "observed"
            ? tr("ui.services.unstacked")
            : ownership === "mixed"
              ? tr("ui.serviceCards.ownershipMixed")
              : undefined}
        locked={applicationLocked(application)}
        lockedReason={serviceLockReason(lockedComponent?.mutation_lock)}
        actions={heroActions}
      />
    </BrandLogoScope>

    {#if repairNotice}
      <p
        class="rounded-lg border border-warning/50 bg-warning/10 p-3 text-sm text-foreground"
        role="status"
        data-testid="application-repair-notice"
      >
        {repairNotice}
      </p>
    {/if}

    {#each application.components as component (component.id)}
      {#if component.adopted_incident && incidentShown(component.adopted_incident)}
        <ApplicationAdoptedIncident
          {component}
          incident={component.adopted_incident}
          named={application.components.length > 1}
          {tracker}
          onRestart={onRestartComponent}
          {onReloadQuietly}
        />
      {/if}
    {/each}

    {#each actionLines as line (line.componentId)}
      {@const job = line.job}
      <div
        class="rounded-lg border p-3 text-xs {job.applicationOutcome?.result ===
          'rollback_failed' || job.applicationOutcome?.result === 'unresolved'
          ? 'border-destructive/50 bg-destructive/10'
          : job.applicationOutcome?.result === 'rolled_back' ||
              actionState(job) === 'pending_verification'
            ? 'border-warning/50 bg-warning/10'
            : 'border-border/70 bg-muted/25'}"
        role={actionFailed(job) ? "alert" : "status"}
        aria-busy={isActionActive(job)}
        data-testid="application-job-status"
        data-outcome={job.applicationOutcome?.result}
      >
        <p class="font-medium text-foreground">
          {tr("ui.serviceCards.jobLine", {
            name: line.name,
            action: actionLabel(job.action),
            state: stateLabel(actionState(job)),
          })}
          {#if job.converging}{tr("ui.services.verifying")}{/if}
        </p>
        {#if job.detail}<p class="mt-1 text-muted-foreground">
            {job.detail}
          </p>{/if}
      </div>
    {/each}

    {#each ownApplicationComponents(application.components) as component (component.id)}
      <OwnApplicationPanel {component} onChanged={onReloadQuietly} />
    {/each}

    <ApplicationVersionCard
      {application}
      {version}
      {ownVersion}
      {ownApplicationOnly}
      {databases}
      {tracker}
      {versionUpdatable}
      {onRequestVersionUpdate}
      {onUpdateComponent}
    />

    <ApplicationAccessCard
      {application}
      {baseOpenUrl}
      {openUrl}
      {accessUrls}
      {terminalTargets}
      {serverAccess}
      {serverAccessLoading}
      {terminalEnabled}
      {terminalFactsOn}
      {terminalOpens}
      {onOpenComponentTerminal}
      {connectGuide}
    />

    {#if keyLinks.length > 0 || officialClients.length > 0}
      <KfCardShell
        tag="section"
        accent="muted"
        class="p-4"
        aria-labelledby="resources-title"
        data-testid="application-links-and-clients"
      >
        <h2 id="resources-title" class="text-base font-semibold">
          {tr("ui.serviceDetail.resources.title")}
        </h2>
        {#if keyLinks.length > 0}
          <div class="mt-3 space-y-2">
            <h3
              class="text-xs font-medium uppercase tracking-wide text-muted-foreground"
            >
              {tr("ui.serviceDetail.resources.links")}
            </h3>
            <ul class="flex flex-wrap gap-2">
              {#each keyLinks as link (link.href)}
                <li>
                  <a
                    href={link.href}
                    target="_blank"
                    rel="noopener noreferrer"
                    class="inline-flex items-center gap-1.5 rounded-md border border-border bg-background/60 px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:border-primary/50 hover:bg-muted/50"
                  >
                    <BookOpen class="h-3.5 w-3.5 text-muted-foreground" />
                    <span>
                      {link.label ||
                        (link.kind === "docs"
                          ? tr("ui.serviceDetail.resources.docs")
                          : tr("ui.serviceDetail.resources.website"))}
                    </span>
                    <ExternalLink class="h-3 w-3 text-muted-foreground" />
                  </a>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
        {#if officialClients.length > 0}
          <div class="mt-4 space-y-2">
            <h3
              class="text-xs font-medium uppercase tracking-wide text-muted-foreground"
            >
              {tr("ui.serviceDetail.resources.clients")}
            </h3>
            <ul class="flex flex-wrap gap-2">
              {#each officialClients as client (client.href)}
                <li>
                  <a
                    href={client.href}
                    target="_blank"
                    rel="noopener noreferrer"
                    class="inline-flex items-center gap-1.5 rounded-md border border-border bg-background/60 px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:border-primary/50 hover:bg-muted/50"
                  >
                    <Download class="h-3.5 w-3.5 text-muted-foreground" />
                    <span>{client.label}</span>
                    {#if client.meta}
                      <span class="text-muted-foreground">· {client.meta}</span>
                    {/if}
                    <ExternalLink class="h-3 w-3 text-muted-foreground" />
                  </a>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
      </KfCardShell>
    {/if}

    <KfCardShell
      tag="section"
      accent="muted"
      class="p-4"
      aria-labelledby="health-title"
    >
      <h2 id="health-title" class="text-base font-semibold">
        {tr("ui.services.health")}
      </h2>
      {#if application.components.length === 0}
        <EmptyState
          size="inline"
          class="mt-2"
          title={tr("ui.serviceDetail.components.empty")}
        />
      {:else}
        <ul class="mt-3 grid gap-2 sm:grid-cols-2">
          {#each application.components as component (component.id)}
            {@const healthState = (component.health.state || "")
              .trim()
              .toLowerCase()}
            <li
              class="flex flex-wrap items-center gap-2.5 rounded-lg bg-muted/30 px-2.5 py-2"
            >
              <span
                class="h-2 w-2 shrink-0 rounded-full {healthState === 'healthy'
                  ? 'bg-success'
                  : ['unhealthy', 'error', 'failed', 'degraded'].includes(
                        healthState,
                      )
                    ? 'bg-destructive'
                    : healthState === 'starting'
                      ? 'bg-warning'
                      : 'bg-muted-foreground'}"
              ></span>
              <span class="min-w-0 flex-1 truncate font-mono text-xs"
                >{component.name || component.service_key}</span
              >
              <span class="shrink-0 text-xs text-muted-foreground"
                >{serviceHealthLabel(
                  component.health,
                  component.observed_state,
                )}</span
              >
            </li>
          {/each}
        </ul>
      {/if}
    </KfCardShell>
  </div>

  <ApplicationRuntimeFactsCard
    {application}
    {server}
    {stack}
    {placement}
    {ownership}
    onReload={onReloadQuietly}
  />
</div>
