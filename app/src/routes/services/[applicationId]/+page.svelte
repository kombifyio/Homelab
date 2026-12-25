<script lang="ts">
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import {
    tr,
    trn,
    formatDate,
    formatDateTime,
    stateLabel,
    type MessageKey,
  } from "#lib/i18n.svelte.js";
  import { onMount, untrack } from "svelte";
  import { fromStore } from "svelte/store";
  import { features } from "#lib/stores/features.js";
  import {
    terminalFactText,
    terminalFactsShown,
  } from "#lib/components/server-access/terminal-facts.js";
  import { page } from "$app/state";
  import { goto, replaceState } from "$app/navigation";
  import {
    Activity,
    ArrowLeft,
    BookOpen,
    Download,
    ExternalLink,
    Loader2,
    RefreshCw,
    Server,
    TerminalSquare,
    Trash2,
  } from "@lucide/svelte";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import { ServiceCard, type ServicePlacement } from "@kombiverselabs/ui/service";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import {
    Button as LinkButton,
    SegmentedControl,
    Tabs,
  } from "@kombiverselabs/ui/primitives";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import AppLogoControl from "#lib/components/dashboard/AppLogoControl.svelte";
  import ConnectDevicesGuide from "#lib/components/dashboard/ConnectDevicesGuide.svelte";
  import { appLogoKey } from "#lib/app-logo-overrides.svelte.js";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import ServiceHomeAssistantConnector from "#lib/components/ServiceHomeAssistantConnector.svelte";
  import ServiceAdoptionDialog from "#lib/components/inventory/ServiceAdoptionDialog.svelte";
  import OwnApplicationPanel from "#lib/components/inventory/OwnApplicationPanel.svelte";
  import { listJobs, type JobDetail } from "#lib/api/jobs.js";
  import {
    listServiceRegistry,
    type ServiceRegistryPayload,
  } from "#lib/api/registry.js";
  import { getServerAccess, type ServerAccess } from "#lib/api/server-access.js";
  import {
    getServiceApplication,
    isManagedHomeAssistant,
    type CanonicalService,
    type ServiceApplication,
  } from "#lib/api/services.js";
  import {
    buildConnectDevicesConfig,
    catalogDownloads,
    catalogLinks,
    containerTerminalTarget,
  } from "#lib/services/application-access.js";
  import { applicationEntryUrl } from "#lib/dashboard/homelab-model.js";
  import {
    openServiceUrl,
    recommendationText,
    serviceCardLogo,
    serviceCardLogoDomain,
    serviceCardLogoSrc,
    serviceCardStatus,
    serviceCardStatusMessage,
    serviceCardUpdate,
    serviceCardVersionNotice,
    serviceCardUpdateClass,
    serviceCardUpdateDetail,
    serviceCardLabels,
    advisorySeverityLabel,
    serviceCardVersion,
    serviceHealthLabel,
    serviceIsLocked,
    serviceLockReason,
    homeUpdateFirstText,
    latestVersionUnknownText,
    serviceOpenUrl,
    updatePathText,
    versionSourceText,
    type GovernedServiceAction,
  } from "#lib/service-card-adapter.js";
  import { applicationReading } from "#lib/services/application-reading.js";
  import {
    ServiceActionTracker,
    actionFailed,
    actionState,
    applicationUpdateOutcome,
    applicationUpdateOutcomeText,
    isActionActive,
  } from "#lib/services/service-action-tracker.svelte.js";
  import {
    actionLabel,
    adoptionUnavailableReason,
    applicationActionLines,
    applicationCardActions,
    componentCardActions,
    runApplicationAction,
    runApplicationVersionUpdate,
    runComponentAction,
    type ApplicationAction,
  } from "#lib/services/application-actions.js";
  import ApplicationDatabase from "#lib/components/services/ApplicationDatabase.svelte";
  import {
    applicationDatabases,
    isDatabaseMove,
    recordedUpdateAction,
  } from "#lib/services/database-move.js";
  import {
    applicationLocked,
    applicationOwnership,
    applicationPlacement,
    applicationVersion,
    componentGrants,
    componentState,
    logsTarget,
    runtimePlacement,
    updateTarget,
  } from "#lib/services/application-card.js";
  import type { ApplicationVersionOffer } from "#lib/api/services.js";
  import {
    applicationRemoval,
    loadInstalledUseCases,
    type InstalledUseCasesByStack,
  } from "#lib/services/use-case-owner.js";

  type TabId = "overview" | "components" | "logs" | "activity" | "settings";
  const TABS: readonly TabId[] = [
    "overview",
    "components",
    "logs",
    "activity",
    "settings",
  ];

  function parseTab(value: string | null): TabId {
    return TABS.find((candidate) => candidate === value) ?? "overview";
  }

  const applicationId = $derived(page.params.applicationId ?? "");
  let application = $state<ServiceApplication | null>(null);
  let registry = $state<ServiceRegistryPayload | null>(null);
  let loading = $state(true);
  let loadError = $state<string | null>(null);
  let actionError = $state<string | null>(null);
  let tab = $state<TabId>(parseTab(page.url.searchParams.get("tab")));
  let logComponentId = $state<string>(
    page.url.searchParams.get("component") ?? "",
  );
  let adoption = $state<{ service: CanonicalService; release: boolean } | null>(
    null,
  );
  /** Installed use cases of the application's StackKit, for "Remove". */
  let installedUseCases = $state<InstalledUseCasesByStack | null>(null);
  const loadTerminalModal = () =>
    import("#lib/components/server-access/ServerTerminalModal.svelte");
  let serverAccess = $state<ServerAccess | null>(null);
  let serverAccessLoading = $state(false);
  let containerTerminal = $state<{
    serverId: string;
    serverName: string;
    container: string;
  } | null>(null);

  interface RecordedActivity {
    loading: boolean;
    loaded: boolean;
    error: string | null;
    jobs: JobDetail[];
  }
  let recorded = $state<RecordedActivity>({
    loading: false,
    loaded: false,
    error: null,
    jobs: [],
  });

  let mounted = false;
  const tracker = new ServiceActionTracker({
    refresh: () => reloadQuietly(),
    reading: (serviceId) =>
      applicationReading(application?.components ?? [], serviceId),
  });

  onMount(() => {
    mounted = true;
    tracker.start();
    void load();
    const interval = setInterval(() => {
      if (tracker.hasActiveJobs() || tracker.hasConverging()) {
        void tracker.tick();
      }
    }, 3000);
    return () => {
      mounted = false;
      tracker.stop();
      clearInterval(interval);
    };
  });

  async function load() {
    loading = true;
    loadError = null;
    try {
      application = await getServiceApplication(applicationId);
    } catch (cause) {
      loadError =
        cause instanceof Error
          ? cause.message
          : tr("ui.servicesApplicationId.applicationDetailsCouldNotBe");
    } finally {
      loading = false;
    }
    // Stack, server and provider names are context, not the page's subject:
    // the page renders without them when the registry is unreachable.
    listServiceRegistry()
      .then((payload) => {
        if (mounted) registry = payload;
      })
      .catch(() => undefined);
    if (application?.kit_deployment_id) {
      loadInstalledUseCases([application.kit_deployment_id])
        .then((installed) => {
          if (mounted) installedUseCases = installed;
        })
        .catch(() => undefined);
    }
    if (application?.server_id) {
      serverAccessLoading = true;
      getServerAccess(application.server_id)
        .then((access) => {
          if (mounted) serverAccess = access;
        })
        .catch(() => {
          if (mounted) serverAccess = null;
        })
        .finally(() => {
          if (mounted) {
            serverAccessLoading = false;
            openTerminalFromLocation();
          }
        });
    }
  }

  /** Re-read the application after a mutation without blanking the page. */
  async function reloadQuietly() {
    try {
      const next = await getServiceApplication(applicationId);
      if (mounted) application = next;
    } catch {
      // Keep the last-known-good application; the next poll tries again.
    }
    if (mounted && recorded.loaded) void loadActivity();
  }

  function setTab(next: TabId) {
    tab = next;
    const url = new URL(location.href);
    if (next === "overview") url.searchParams.delete("tab");
    else url.searchParams.set("tab", next);
    if (next !== "logs") url.searchParams.delete("component");
    replaceState(url, {});
  }

  function selectLogComponent(id: string) {
    logComponentId = id;
    const url = new URL(location.href);
    url.searchParams.set("component", id);
    replaceState(url, {});
  }

  const placementContext = $derived({
    servers: registry?.servers ?? [],
    kitDeployments: registry?.kit_deployments ?? [],
  });
  const registryServiceFor = (runtime: CanonicalService) =>
    registry?.services.find((service) => service.id === runtime.id);

  const placement = $derived(
    application
      ? applicationPlacement(application, placementContext, registryServiceFor)
      : "unknown",
  );
  /**
   * An app StackKits runs as an own application has no catalog version fact;
   * its running image tag is the version (a digest-pinned image has none).
   */
  const ownVersion = $derived.by(() => {
    const image = application?.components.find((c) => c.own_application)
      ?.own_application?.status?.image;
    if (!image || image.includes("@")) return undefined;
    const tag = image.slice(image.lastIndexOf("/") + 1).split(":")[1];
    return tag || undefined;
  });
  const ownApplicationOnly = $derived(
    Boolean(application?.components.some((c) => c.own_application)),
  );

  /**
   * "Remove" of an application of the homelab: the remove flow of the use
   * case that installed it. An own application removes in its own panel on
   * the overview; a container outside the homelab has nothing to remove.
   */
  const removal = $derived.by(() => {
    if (!application || ownApplicationOnly) return undefined;
    if (applicationOwnership(application) === "observed") return undefined;
    return applicationRemoval({
      stackId: application.kit_deployment_id,
      identities: [
        application.application_key,
        ...application.components.flatMap((component) => [
          component.application_key,
          component.service_key,
          component.name,
        ]),
      ],
      installed: installedUseCases,
    });
  });

  const version = $derived(
    application ? applicationVersion(application) : undefined,
  );
  /** The databases of this application, each with its own release line. */
  const databases = $derived(applicationDatabases(application?.components ?? []));
  /** A database move states its own progress and result in its own row. */
  const actionLines = $derived(
    application
      ? applicationActionLines(application, tracker, actionError).filter(
          (line) =>
            !isDatabaseMove(
              application?.components.find((c) => c.id === line.componentId),
              line.job,
            ),
        )
      : [],
  );
  const server = $derived(
    registry?.servers.find(
      (candidate) => candidate.id === application?.server_id,
    ),
  );
  const stack = $derived(
    registry?.kit_deployments.find(
      (candidate) => candidate.id === application?.kit_deployment_id,
    ),
  );
  const logo = $derived(
    application
      ? serviceCardLogo(
          application.catalog ?? application.components[0]?.catalog,
          application.application_key,
          [application.application_key, application.display_name],
        )
      : { domain: "", src: undefined },
  );
  const status = $derived(
    application ? serviceCardStatus({ status: application.status }) : "unknown",
  );
  const ownership = $derived(
    application ? applicationOwnership(application) : "unknown",
  );
  const lockedComponent = $derived(
    application?.components.find((component) =>
      serviceIsLocked(component.mutation_lock),
    ),
  );
  const logComponent = $derived(
    application
      ? (application.components.find(
          (component) => component.id === logComponentId,
        ) ??
          logsTarget(application) ??
          application.components[0])
      : undefined,
  );
  const baseOpenUrl = $derived(
    application ? serviceOpenUrl(application.access) : undefined,
  );
  const openUrl = $derived(
    application
      ? applicationEntryUrl(application.components, baseOpenUrl)
      : undefined,
  );
  const effectiveCatalog = $derived(
    application?.catalog ?? application?.components[0]?.catalog,
  );
  const keyLinks = $derived(
    catalogLinks(effectiveCatalog, application?.display_name),
  );
  const officialClients = $derived(catalogDownloads(effectiveCatalog));
  const connectGuide = $derived(
    application
      ? buildConnectDevicesConfig({
          url: baseOpenUrl,
          catalog: effectiveCatalog,
          members: application.components,
          applicationKey: application.application_key,
        })
      : undefined,
  );
  const terminalTargets = $derived(
    (application?.components ?? []).flatMap((component) => {
      const target = containerTerminalTarget(component);
      return target ? [{ component, ...target }] : [];
    }),
  );
  const terminalEnabled = $derived(
    Boolean(serverAccess?.application_terminal.available),
  );
  // With the Guard terminal shown, each container's own fact decides and a
  // closed one says why; the server's reason is said once above the list.
  const featureFlags = fromStore(features.allFeatures);
  const terminalFactsOn = $derived(terminalFactsShown(featureFlags.current));
  // A container terminal is offered only where a session can open: the
  // server's application terminal and the container's own fact.
  const terminalOpens = (component: CanonicalService) =>
    terminalFactsOn
      ? terminalEnabled && component.terminal?.available === true
      : terminalEnabled;

  function openComponentTerminal(component: CanonicalService) {
    const target = containerTerminalTarget(component);
    if (!target || !terminalOpens(component)) return;
    containerTerminal = {
      ...target,
      serverName: server?.name || target.serverId,
    };
  }

  function openTerminalFromLocation() {
    if (typeof location === "undefined") return;
    const url = new URL(location.href);
    if (url.searchParams.get("terminal") !== "1") return;
    url.searchParams.delete("terminal");
    replaceState(url, {});
    const primary = terminalTargets[0];
    if (primary && terminalOpens(primary.component)) {
      containerTerminal = {
        serverId: primary.serverId,
        container: primary.container,
        serverName: server?.name || primary.serverId,
      };
    }
  }

  async function requestApplicationAction(action: ApplicationAction) {
    if (!application) return;
    actionError = null;
    const error = await runApplicationAction(tracker, application, action);
    if (error) actionError = error;
  }

  /**
   * A newer version the owner may pick behind "Show newer versions": every
   * version of the same major while the setting asks or updates automatically, only
   * the security fix while updates arrive with StackKits releases. The
   * server re-checks the same policy.
   */
  function versionUpdatable(offer: ApplicationVersionOffer): boolean {
    if (!application || !offer.digest || !updateTarget(application)) {
      return false;
    }
    const facts = applicationVersion(application);
    if (facts?.update_mode !== "application_update") return false;
    // A major version moves only with a StackKits release.
    if (offer.recommendation?.step === "major") return false;
    if (facts.update_setting === "with_stackkits_releases") {
      return facts.security_fix?.version === offer.version;
    }
    return true;
  }

  async function requestVersionUpdate(offer: ApplicationVersionOffer) {
    if (!application) return;
    actionError = null;
    const error = await runApplicationVersionUpdate(tracker, application, offer);
    if (error) actionError = error;
  }

  /** Collect one redacted log page for a component through the governed job. */
  async function fetchLogs(component: CanonicalService) {
    actionError = null;
    const error = await tracker.run(component, "logs");
    if (error) actionError = error;
  }

  async function requestComponentAction(
    component: CanonicalService,
    action: GovernedServiceAction,
  ) {
    if (action === "logs") {
      selectLogComponent(component.id);
      setTab("logs");
      return;
    }
    actionError = null;
    const error = await runComponentAction(tracker, component, action);
    if (error) actionError = error;
  }

  // What became of the automatic repair, once per application however many of
  // its components are down.
  const repairNotice = $derived.by(() => {
    const refusals = (application?.components ?? []).flatMap(
      (component) => component.health.repair_refusal ?? [],
    );
    if (refusals.length === 0) return undefined;
    return refusals.includes("permission")
      ? tr("ui.serviceDetail.health.repairNotPermitted")
      : tr("ui.serviceDetail.health.repairFailed");
  });
  const heroActions = $derived(
    application
      ? applicationCardActions(application, tracker, {
          onLogs: (target) => {
            selectLogComponent(target.id);
            setTab("logs");
          },
          onRun: (action) => void requestApplicationAction(action),
          onAdopt: (target) => (adoption = { service: target, release: false }),
          onOpen: (url) => openServiceUrl({ url }),
        })
      : [],
  );

  function componentActions(component: CanonicalService) {
    const url = applicationEntryUrl(
      [component],
      serviceOpenUrl({
        open_url:
          typeof component.access.url === "string"
            ? component.access.url
            : undefined,
      }),
    );
    return componentCardActions(component, tracker, {
      onAction: (action) => void requestComponentAction(component, action),
      onAdopt: () => (adoption = { service: component, release: false }),
      onOpen: url ? () => openServiceUrl({ url }) : undefined,
    });
  }

  function componentPlacement(component: CanonicalService) {
    return runtimePlacement(
      component,
      registryServiceFor(component),
      placementContext,
    );
  }

  // Logs: fetch once when the tab opens on a component that can serve them.
  $effect(() => {
    const component = logComponent;
    if (tab !== "logs" || !component) return;
    untrack(() => {
      if (
        componentGrants(component, "logs") &&
        !tracker.logs[component.id] &&
        !isActionActive(tracker.jobs[component.id])
      ) {
        void fetchLogs(component);
      }
    });
  });

  // Activity: load the recorded operations once when the tab first opens.
  $effect(() => {
    if (tab !== "activity" || !application) return;
    untrack(() => {
      if (!recorded.loaded && !recorded.loading) void loadActivity();
    });
  });

  function receiptOf(job: JobDetail): Record<string, unknown> | undefined {
    const result = job.result;
    if (!result || typeof result !== "object") return undefined;
    const receipt = (result as Record<string, unknown>).service_action_receipt;
    return receipt && typeof receipt === "object"
      ? (receipt as Record<string, unknown>)
      : undefined;
  }

  async function loadActivity() {
    if (!application) return;
    const ids = new Set(
      application.components.map((component) => component.id),
    );
    recorded = { ...recorded, loading: true, error: null };
    try {
      const result = await listJobs({
        kitDeploymentId: application.kit_deployment_id,
        limit: 100,
      });
      const jobs = result.items.filter((job) => {
        const receipt = receiptOf(job);
        const payloadService = job.payload?.service_id;
        return (
          (typeof receipt?.service_id === "string" &&
            ids.has(receipt.service_id)) ||
          (typeof payloadService === "string" && ids.has(payloadService)) ||
          (job.target_id !== undefined && ids.has(job.target_id))
        );
      });
      recorded = { loading: false, loaded: true, error: null, jobs };
    } catch (cause) {
      recorded = {
        ...recorded,
        loading: false,
        loaded: true,
        error:
          cause instanceof Error
            ? cause.message
            : tr("ui.serviceDetail.activityLoadFailed"),
      };
    }
  }

  // What an update came to in plain words; the job's own error names codes.
  function updateResultText(
    job: JobDetail,
    receipt: Record<string, unknown> | undefined,
  ): string | undefined {
    const outcome =
      receipt?.action === "application_update"
        ? applicationUpdateOutcome(job.result)
        : undefined;
    if (!outcome || outcome.component_ref) return undefined;
    return applicationUpdateOutcomeText(outcome, {
      version: typeof receipt?.version === "string" ? receipt.version : "",
      digest: "",
    });
  }

  interface ActivityRow {
    id: string;
    title: string;
    state: string;
    time: string;
    detail?: string;
    session: boolean;
  }

  const activityRows = $derived.by<ActivityRow[]>(() => {
    if (!application) return [];
    const names = new Map(
      application.components.map((component) => [component.id, component.name]),
    );
    const recordedIds = new Set(recorded.jobs.map((job) => job.id));
    const rows: ActivityRow[] = recorded.jobs.map((job) => {
      const receipt = receiptOf(job);
      const serviceId =
        typeof receipt?.service_id === "string" ? receipt.service_id : "";
      const action =
        receipt?.action === "application_update"
          ? recordedUpdateAction(receipt)
          : typeof receipt?.action === "string"
            ? receipt.action
            : "";
      return {
        id: job.id,
        title: [
          action ? actionLabel(action) : stateLabel(job.type),
          names.get(serviceId),
        ]
          .filter(Boolean)
          .join(" · "),
        state: job.state,
        time: job.updated_at || job.created_at,
        detail:
          updateResultText(job, receipt) ??
          (job.error || job.message || undefined),
        session: false,
      };
    });
    for (const entry of tracker.history) {
      if (entry.jobId && recordedIds.has(entry.jobId)) continue;
      rows.push({
        id: entry.id,
        title: `${actionLabel(entry.action)} · ${entry.serviceName}`,
        state: entry.state,
        time: entry.updatedAt,
        detail: entry.detail,
        session: true,
      });
    }
    return rows.sort((left, right) => right.time.localeCompare(left.time));
  });

  function stateTone(state: string): string {
    const value = state.toLowerCase();
    if (["completed", "running", "healthy", "reachable"].includes(value)) {
      return "border-success/40 text-success";
    }
    if (
      ["failed", "error", "cancelled", "canceled", "unhealthy"].includes(value)
    ) {
      return "border-destructive/40 text-destructive";
    }
    return "border-border text-muted-foreground";
  }

  function when(value?: string): string {
    return value ? formatDateTime(value) : tr("ui.serviceCards.notObserved");
  }

  const logState = $derived(
    logComponent ? tracker.logs[logComponent.id] : undefined,
  );
  const logJob = $derived(
    logComponent ? tracker.jobs[logComponent.id] : undefined,
  );

  function onAdoptionClose() {
    adoption = null;
  }

  const accessUrls = $derived(
    (application?.components ?? []).flatMap((component) => {
      const base = serviceOpenUrl({
        open_url:
          typeof component.access.url === "string"
            ? component.access.url
            : undefined,
      });
      const url = applicationEntryUrl([component], base);
      return url ? [{ component, displayUrl: base ?? url, url }] : [];
    }),
  );
</script>

{#if adoption}{#key `${adoption.service.id}:${adoption.release}`}<ServiceAdoptionDialog
      service={adoption.service}
      release={adoption.release}
      onClose={onAdoptionClose}
      onComplete={reloadQuietly}
    />{/key}{/if}

{#if containerTerminal}
  <LazyView
    load={loadTerminalModal}
    props={{
      serverId: containerTerminal.serverId,
      serverName: containerTerminal.serverName,
      container: containerTerminal.container,
      onClose: () => (containerTerminal = null),
    }}
    onAbort={() => (containerTerminal = null)}
  />
{/if}

<div class="service-detail p-4 md:p-6" data-testid="service-application-detail">
  <PageHeader
    class="service-heading"
    title={application?.display_name ||
      tr("ui.servicesApplicationId.applicationDetails")}
  >
    {#snippet actions()}
      <Button
        variant="ghost"
        class="service-back"
        ariaLabel={tr("ui.servicesApplicationId.backToServices")}
        onclick={() => goto("/services")}
      >
        <ArrowLeft class="h-4 w-4 shrink-0 rtl:rotate-180" />
        <span class="service-back-label">{tr("ui.servicesApplicationId.backToServices")}</span>
      </Button>
    {/snippet}
  </PageHeader>

  {#if loading}
    <LoadingNote
      label={tr("ui.serviceDetail.loading")}
      testid="application-detail-loading"
    />
  {:else if loadError}
    <ErrorCallout
      testId="application-detail-error"
      message={loadError}
      onRetry={() => void load()}
      retryLabel={tr("ui.serviceDetail.retry")}
    />
  {:else if application}
    {#if actionError}
      <ErrorCallout
        class="mb-4"
        testId="application-detail-action-error"
        message={actionError}
      />
    {/if}

    {@const componentCount = application.components.length}
    <Tabs
      class="service-sections"
      tabs={TABS.map((id) => ({
        id,
        label: tr(`ui.serviceDetail.tab.${id}`),
        badge: id === "components" ? componentCount : undefined,
      }))}
      value={tab}
      onchange={(id) => setTab(parseTab(id))}
      label={tr("ui.serviceDetail.tabsLabel")}
      testId="application-tab"
    >
      {#snippet panel(id)}
    <!-- A snippet is a deferred function, so the narrowing of the branch above
         does not reach it; this guard restores it for the type checker. -->
    {#if !application}{:else if id === "overview"}
      <div
        class="grid gap-6 xl:grid-cols-[minmax(0,1fr)_22rem]"
        data-testid="application-panel-overview"
      >
        <div class="min-w-0 space-y-6">
          <BrandLogoScope domain={logo.domain}>
            <ServiceCard
              name={application.display_name}
              description={trn(
                "ui.services.componentsOn",
                application.components.length,
                {
                  server: server?.name || application.server_id,
                },
              )}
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
              statusLabel={stateLabel(application.status)}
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

          {#each actionLines as line (line.componentId)}
            {@const job = line.job}
            <div
              class="rounded-lg border p-3 text-xs {job.applicationOutcome
                ?.result === 'rollback_failed' ||
              job.applicationOutcome?.result === 'unresolved'
                ? 'border-destructive/50 bg-destructive/10'
                : job.applicationOutcome?.result === 'rolled_back'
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

          {#each application.components.filter((c) => c.own_application) as component (component.id)}
            <OwnApplicationPanel {component} onChanged={reloadQuietly} />
          {/each}

          {#if version || ownVersion || !ownApplicationOnly}
          <KfCardShell
            tag="section"
            accent="muted"
            class="p-4"
            aria-labelledby="version-title"
          >
            <h2 id="version-title" class="text-base font-semibold">
              {tr("ui.serviceDetail.version.title")}
            </h2>
            {#if !version && ownVersion}
              <dl class="mt-3 grid gap-3 text-sm sm:grid-cols-2">
                <div>
                  <dt class="text-muted-foreground">
                    {tr("ui.serviceDetail.version.installed")}
                  </dt>
                  <dd class="font-mono" data-testid="own-app-version">{ownVersion}</dd>
                </div>
              </dl>
            {:else if version}
              <dl class="mt-3 grid gap-3 text-sm sm:grid-cols-2">
                <div>
                  <dt class="text-muted-foreground">
                    {tr("ui.serviceDetail.version.installed")}
                  </dt>
                  <dd class="font-mono">
                    {version.current ??
                      tr("ui.serviceDetail.version.notMeasured")}
                  </dd>
                </div>
                <div>
                  <dt class="text-muted-foreground">
                    {tr("ui.serviceDetail.version.latest")}
                  </dt>
                  <dd class="font-mono">
                    {#if version.latest}
                      {version.latest}
                      {#if homeUpdateFirstText(version)}
                        <span
                          class="mt-1 block font-sans text-xs text-muted-foreground"
                          data-testid="application-home-update-first"
                          >{homeUpdateFirstText(version)}</span
                        >
                      {:else if !version.update_available}
                        <span class="ml-1 font-sans text-xs text-success"
                          >{tr("ui.serviceDetail.version.upToDate")}</span
                        >
                      {:else if serviceCardUpdateDetail(version)}
                        <span
                          class="ml-1 font-sans text-xs {version.security_fix
                            ? 'text-destructive'
                            : 'text-muted-foreground'}"
                          data-testid="application-update-detail"
                          >{serviceCardUpdateDetail(version)}</span
                        >
                      {/if}
                    {:else}
                      <span class="font-sans text-muted-foreground">
                        {latestVersionUnknownText(version.reason_code)}
                      </span>
                    {/if}
                  </dd>
                </div>
                {#if version.image}
                  <div class="sm:col-span-2">
                    <dt class="text-muted-foreground">
                      {tr("ui.serviceDetail.version.image")}
                    </dt>
                    <dd class="break-all font-mono text-xs">{version.image}</dd>
                  </div>
                {/if}
                {#if version.source}
                  <div>
                    <dt class="text-muted-foreground">
                      {tr("ui.servicesApplicationId.source")}
                    </dt>
                    <dd>{versionSourceText(version.source)}</dd>
                  </div>
                {/if}
                {#if version.update_mode}
                  <div>
                    <dt class="text-muted-foreground">
                      {tr("ui.serviceDetail.version.updatePath")}
                    </dt>
                    <dd>{updatePathText(version.update_mode)}</dd>
                  </div>
                {/if}
                {#if version.evidence_status}
                  <div>
                    <dt class="text-muted-foreground">
                      {tr("ui.serviceDetail.version.evidence")}
                    </dt>
                    <dd data-testid="application-version-evidence">
                      {version.evidence_status === "verified"
                        ? tr("ui.serviceDetail.version.verified")
                        : tr("ui.serviceCards.update.notVerified")}
                    </dd>
                  </div>
                {/if}
                <div>
                  <dt class="text-muted-foreground">
                    {tr("ui.serviceDetail.version.checked")}
                  </dt>
                  <dd>{when(version.observed_at ?? version.checked_at)}</dd>
                </div>
              </dl>
              {#if version.advisories?.length}
                <ul
                  class="mt-3 flex flex-col gap-1.5"
                  data-testid="application-advisories"
                >
                  {#each version.advisories as advisory (advisory.id)}
                    <li class="flex flex-wrap items-center gap-2 text-xs">
                      <span
                        class="rounded px-1.5 py-px text-[10px] font-semibold uppercase tracking-wide {advisory.severity ===
                        'critical'
                          ? 'bg-destructive/15 text-destructive'
                          : advisory.high
                            ? 'bg-warning/15 text-warning'
                            : 'bg-muted text-muted-foreground'}"
                        >{advisorySeverityLabel(advisory.severity)}</span
                      >
                      {#if advisory.url}
                        <a
                          class="font-mono text-primary hover:underline"
                          href={advisory.url}
                          target="_blank"
                          rel="noopener noreferrer">{advisory.id}</a
                        >
                      {:else}
                        <span class="font-mono">{advisory.id}</span>
                      {/if}
                      {#if advisory.affects !== "installed"}
                        <span class="text-muted-foreground"
                          >{tr("ui.serviceDetail.version.mayAffect")}</span
                        >
                      {/if}
                    </li>
                  {/each}
                </ul>
              {/if}
              {#if version.newer_versions?.length}
                <details class="mt-3 text-xs" data-testid="application-newer-versions">
                  <summary class="cursor-pointer text-muted-foreground">
                    {tr("ui.serviceDetail.version.showNewer")}
                  </summary>
                  <ul class="mt-2 flex flex-col gap-1">
                    {#each version.newer_versions as offer (offer.version)}
                      <li class="flex flex-wrap items-center gap-2">
                        <span class="font-mono">{offer.version}</span>
                        <span class="text-muted-foreground"
                          data-testid="application-version-recommendation"
                          >{recommendationText(offer.recommendation)}</span
                        >
                        {#if offer.release_notes_url}
                          <a
                            class="text-primary hover:underline"
                            href={offer.release_notes_url}
                            target="_blank"
                            rel="noopener noreferrer"
                            >{tr("ui.serviceDetail.version.releaseNotes")}</a
                          >
                        {/if}
                        {#if versionUpdatable(offer)}
                          <button
                            type="button"
                            class="ml-auto rounded-md border border-border px-2 py-0.5 font-medium text-foreground hover:bg-muted disabled:opacity-50"
                            disabled={application.components.some((component) =>
                              isActionActive(tracker.jobs[component.id]),
                            )}
                            data-testid="application-version-update"
                            onclick={() => requestVersionUpdate(offer)}
                            >{actionLabel("update")}</button
                          >
                        {/if}
                      </li>
                    {/each}
                  </ul>
                </details>
              {/if}
            {:else}
              <p class="mt-2 text-sm text-muted-foreground">
                {tr("ui.serviceDetail.version.none")}
              </p>
            {/if}
            {#each databases as entry (entry.component.id)}
              <div class="mt-4">
                <ApplicationDatabase
                  {...entry}
                  app={application.display_name}
                  members={application.components}
                  {tracker}
                />
              </div>
            {/each}
          </KfCardShell>
          {/if}

          <KfCardShell
            tag="section"
            accent="muted"
            class="p-4"
            aria-labelledby="access-title"
          >
            <h2 id="access-title" class="text-base font-semibold">
              {tr("ui.serviceDetail.access.title")}
            </h2>
            <div class="mt-3 flex flex-wrap items-center gap-3">
              {#if application.access.address || openUrl}
                <span class="min-w-0 flex-1 truncate font-mono text-sm"
                  >{baseOpenUrl ?? application.access.address}</span
                >
                {#if openUrl}
                  <Button
                    size="sm"
                    onclick={() => openServiceUrl({ url: openUrl })}
                  >
                    <ExternalLink class="h-3.5 w-3.5" />
                    {tr("ui.servicesApplicationId.openService")}
                  </Button>
                {/if}
              {:else}
                <p class="text-sm text-muted-foreground">
                  {stateLabel(
                    application.access.reason ||
                      tr("ui.servicesApplicationId.noReachableAddressReported"),
                  )}
                </p>
              {/if}
            </div>
            {#if application.access.kind !== "unavailable"}
              <p
                class="mt-2 text-xs text-muted-foreground"
                data-testid="application-access-kind"
              >
                {application.access.kind === "public"
                  ? tr("ui.servicesApplicationId.addressOpensApp")
                  : application.access.kind === "internal"
                    ? tr("ui.services.internalAddressOnlyOpenIt")
                    : tr("ui.servicesApplicationId.addressUnknown")}
              </p>
            {/if}
            {#if accessUrls.length > 0}
              <ul class="mt-3 space-y-1.5">
                {#each accessUrls as entry (entry.component.id)}
                  <li
                    class="flex items-center gap-2 rounded-md bg-muted/30 px-2.5 py-1.5 text-xs"
                  >
                    <span class="font-medium">{entry.component.name}</span>
                    <span
                      class="min-w-0 flex-1 truncate font-mono text-muted-foreground"
                      >{entry.displayUrl}</span
                    >
                    <Button
                      variant="ghost"
                      size="sm"
                      onclick={() => openServiceUrl({ url: entry.url })}
                      >{tr("ui.services.open")}</Button
                    >
                  </li>
                {/each}
              </ul>
            {/if}

            {#if terminalTargets.length > 0}
              <div
                class="mt-4 space-y-2 border-t border-border/60 pt-4"
                data-testid="application-container-terminal"
              >
                <div class="flex items-center justify-between gap-2">
                  <span class="text-xs font-medium text-foreground">
                    {tr("ui.serviceDetail.access.containerTerminal")}
                  </span>
                  {#if terminalFactsOn}
                    {#if serverAccess && !serverAccess.application_terminal.available}
                      <span
                        class="text-xs text-muted-foreground"
                        data-testid="application-terminal-reason"
                      >
                        {terminalFactText(serverAccess.application_terminal.reason)}
                      </span>
                    {/if}
                  {:else if !serverAccessLoading && !terminalEnabled}
                    <span class="text-xs text-muted-foreground">
                      {terminalFactText(
                        serverAccess?.application_terminal.reason ?? "",
                      ) ||
                        tr("ui.serverAccessActions.terminalAccessIsUnavailable")}
                    </span>
                  {/if}
                </div>
                <ul class="space-y-1.5">
                  {#each terminalTargets as entry (entry.component.id)}
                    <li
                      class="flex flex-wrap items-center gap-x-2 gap-y-1 rounded-md bg-muted/30 px-2.5 py-1.5 text-xs"
                    >
                      <span class="min-w-0 flex-1 basis-40 truncate font-mono text-foreground"
                        >{entry.container}</span
                      >
                      {#if !terminalFactsOn || terminalOpens(entry.component)}
                        <Button
                          variant="secondary"
                          size="sm"
                          disabled={!terminalFactsOn && (serverAccessLoading || !terminalEnabled)}
                          testId="application-open-terminal"
                          onclick={() => openComponentTerminal(entry.component)}
                        >
                          <TerminalSquare class="h-3.5 w-3.5" />
                          {tr("ui.serverAccessActions.openTerminal")}
                        </Button>
                      {:else if serverAccess?.application_terminal.available && entry.component.terminal}
                        <span
                          class="text-muted-foreground"
                          data-testid="application-container-terminal-reason"
                          >{terminalFactText(entry.component.terminal.reason)}</span
                        >
                      {/if}
                    </li>
                  {/each}
                </ul>
              </div>
            {/if}

            {#if connectGuide}
              <div class="mt-4 border-t border-border/60 pt-4">
                <ConnectDevicesGuide {...connectGuide} />
              </div>
            {/if}
          </KfCardShell>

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
                  <h3 class="text-xs font-medium uppercase tracking-wide text-muted-foreground">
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
                  <h3 class="text-xs font-medium uppercase tracking-wide text-muted-foreground">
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
                  {@const healthState = (component.health.state || "").trim().toLowerCase()}
                  <li
                    class="flex flex-wrap items-center gap-2.5 rounded-lg bg-muted/30 px-2.5 py-2"
                  >
                    <span
                      class="h-2 w-2 shrink-0 rounded-full {healthState === 'healthy'
                        ? 'bg-success'
                        : ['unhealthy', 'error', 'failed', 'degraded'].includes(healthState)
                          ? 'bg-destructive'
                          : healthState === 'starting'
                            ? 'bg-warning'
                            : 'bg-muted-foreground'}"
                    ></span>
                    <span class="min-w-0 flex-1 truncate font-mono text-xs"
                      >{component.name || component.service_key}</span
                    >
                    <span class="shrink-0 text-xs text-muted-foreground"
                      >{serviceHealthLabel(component.health, component.observed_state)}</span
                    >
                  </li>
                {/each}
              </ul>
            {/if}
          </KfCardShell>
        </div>

        <KfCardShell
          tag="section"
          accent="muted"
          class="h-fit p-4"
          role="complementary"
          aria-labelledby="facts-title"
        >
          <div class="flex items-center gap-2">
            <Server class="h-4 w-4 text-primary" />
            <h2 id="facts-title" class="text-base font-semibold">
              {tr("ui.servicesApplicationId.runtimeAssignment")}
            </h2>
          </div>
          <dl class="mt-4 space-y-3 text-sm">
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.server")}
              </dt>
              <dd class="break-all">
                {server?.name || application.server_id}
                {#if server?.hostname && server.hostname !== server.name}
                  <span class="block font-mono text-xs text-muted-foreground"
                    >{server.hostname}</span
                  >
                {/if}
              </dd>
            </div>
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.serviceDetail.facts.stack")}
              </dt>
              <dd class="break-all">
                {stack?.name || application.kit_deployment_id}
              </dd>
            </div>
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.serviceDetail.facts.placement")}
              </dt>
              <dd>
                {tr(
                  (
                    {
                      cloud: "ui.services.placement.cloud",
                      local: "ui.services.placement.local",
                      managed: "ui.services.placement.managed",
                      serverless: "ui.services.placement.managed",
                      unknown: "ui.services.placement.unknown",
                    } satisfies Record<ServicePlacement, MessageKey>
                  )[placement],
                )}
              </dd>
            </div>
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.management")}
              </dt>
              <dd>
                {ownership === "managed"
                  ? tr("ui.services.stacked")
                  : ownership === "observed"
                    ? tr("ui.services.unstacked")
                    : ownership === "mixed"
                      ? tr("ui.serviceCards.ownershipMixed")
                      : tr("ui.common.unknown")}
              </dd>
            </div>
            {#if application.catalog?.category}
              <div>
                <dt class="text-muted-foreground">
                  {tr("ui.serviceDetail.facts.category")}
                </dt>
                <dd>{stateLabel(application.catalog.category)}</dd>
              </div>
            {/if}
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.applicationKey")}
              </dt>
              <dd class="font-mono text-xs">{application.application_key}</dd>
            </div>
            <div>
              <dt class="text-muted-foreground">
                {tr("ui.servicesApplicationId.freshness")}
              </dt>
              <dd>{when(application.observed_at)}</dd>
            </div>
          </dl>
          <div class="mt-4 border-t border-border pt-4">
            <AppLogoControl
              applicationKey={appLogoKey(application.application_key)}
            />
          </div>
        </KfCardShell>
      </div>
    {:else if id === "components"}
      <div
        data-testid="application-panel-components"
      >
        {#if application.components.length === 0}
          <EmptyState title={tr("ui.serviceDetail.components.empty")} />
        {:else}
          <div class="grid gap-4 md:grid-cols-2 2xl:grid-cols-3">
            {#each application.components as component (component.id)}
              {@const job = tracker.jobs[component.id]}
              {@const componentStatus = serviceCardStatus({
                status: componentState(component),
                management_state: component.management_state,
              })}
              <BrandLogoScope
                domain={serviceCardLogoDomain(
                  component.catalog,
                  component.service_key,
                  component.name,
                )}
              >
                <div
                  data-testid="application-component"
                  data-service-id={component.id}
                >
                  <ServiceCard
                    name={component.name || component.service_key}
                    description={[component.service_key, component.role]
                      .filter(Boolean)
                      .join(" · ")}
                    icon={BrandLogoIcon}
                    logoSrc={serviceCardLogoSrc(
                      serviceCardLogoDomain(
                        component.catalog,
                        component.service_key,
                        component.name,
                      ),
                      { catalog: component.catalog },
                    )}
                    version={serviceCardVersion(component.version)}
                    update={serviceCardUpdate(component.version)}
                    class={serviceCardUpdateClass(component.version)}
                    labels={serviceCardLabels()}
                    placement={componentPlacement(component)}
                    status={componentStatus}
                    statusLabel={stateLabel(componentState(component))}
                    statusMessage={serviceCardStatusMessage({
                      status: componentState(component),
                      management_state: component.management_state,
                    })}
                    managementLabel={component.management_state === "managed"
                      ? tr("ui.services.stacked")
                      : tr("ui.services.unstacked")}
                    desiredState={component.desired_state !==
                    component.observed_state
                      ? component.desired_state || undefined
                      : undefined}
                    observedState={component.desired_state !==
                    component.observed_state
                      ? component.observed_state || undefined
                      : undefined}
                    locked={serviceIsLocked(component.mutation_lock)}
                    lockedReason={serviceLockReason(component.mutation_lock)}
                    actions={componentActions(component)}
                  />
                  {#if job && (job.action !== "logs" || actionFailed(job))}
                    <div
                      class="mt-2 rounded border border-border/70 bg-muted/25 p-2 text-xs"
                      role={actionFailed(job) ? "alert" : "status"}
                    >
                      <p class="font-medium text-foreground">
                        {actionLabel(job.action)}: {stateLabel(actionState(job))}
                        {#if job.converging}{tr("ui.services.verifying")}{/if}
                      </p>
                      {#if job.detail}<p class="mt-1 text-muted-foreground">
                          {job.detail}
                        </p>{/if}
                    </div>
                  {/if}
                </div>
              </BrandLogoScope>
            {/each}
          </div>
        {/if}
      </div>
    {:else if id === "logs"}
      <div
        class="space-y-4"
        data-testid="application-panel-logs"
      >
        {#if !logComponent}
          <EmptyState title={tr("ui.serviceDetail.components.empty")} />
        {:else}
          <div class="flex flex-wrap items-center gap-2">
            <SegmentedControl
              class="flex-wrap"
              items={application.components.map((component) => ({
                value: component.id,
                label: component.name || component.service_key,
              }))}
              value={logComponent.id}
              label={tr("ui.serviceDetail.logs.component")}
              onchange={selectLogComponent}
            />
            <div class="ml-auto flex items-center gap-2">
              {#if logState?.loading || (logJob?.action === "logs" && isActionActive(logJob))}
                <Loader2
                  class="h-3.5 w-3.5 animate-spin text-muted-foreground"
                />
              {/if}
              <Button
                variant="secondary"
                size="sm"
                disabled={!componentGrants(logComponent, "logs") ||
                  isActionActive(logJob)}
                onclick={() => void fetchLogs(logComponent)}
              >
                <RefreshCw class="h-3.5 w-3.5" />
                {logState
                  ? tr("ui.services.refreshLogs")
                  : tr("ui.services.fetchLogs")}
              </Button>
            </div>
          </div>

          {#if !componentGrants(logComponent, "logs")}
            <p class="text-sm text-muted-foreground">
              {tr("ui.serviceDetail.logs.notGranted")}
            </p>
          {/if}
          {#if logState?.error}
            <ErrorCallout message={logState.error} />
          {/if}
          {#if logState && logState.entries.length > 0}
            <ol
              class="max-h-[32rem] space-y-1 overflow-auto rounded-lg border border-border bg-background/60 p-2 font-mono text-[11px]"
              data-testid="application-log-entries"
            >
              {#each logState.entries as entry (`${entry.timestamp}-${entry.message}`)}
                <li class="rounded p-1.5 odd:bg-muted/20">
                  <time class="text-muted-foreground" datetime={entry.timestamp}
                    >{when(entry.timestamp)}</time
                  >
                  <pre
                    class="whitespace-pre-wrap break-words text-foreground">{entry.message}</pre>
                </li>
              {/each}
            </ol>
            {#if logState.nextCursor}
              <Button
                variant="secondary"
                size="sm"
                disabled={isActionActive(logJob)}
                onclick={() => tracker.loadMoreLogs(logComponent)}
                >{tr("ui.services.loadOlderLogs")}</Button
              >
            {/if}
          {:else if logState && !logState.loading && !logState.error}
            <p class="text-sm text-muted-foreground">
              {tr("ui.services.theLastLogPageWas")}
            </p>
          {/if}
        {/if}
      </div>
    {:else if id === "activity"}
      <div
        class="space-y-4"
        data-testid="application-panel-activity"
      >
        <div class="flex items-center justify-between gap-3">
          <p class="text-xs text-muted-foreground">
            {tr("ui.serviceDetail.activity.hint")}
          </p>
          <Button
            variant="secondary"
            size="sm"
            disabled={recorded.loading}
            onclick={() => void loadActivity()}
          >
            <RefreshCw class="h-3.5 w-3.5" />
            {tr("ui.serviceDetail.activity.refresh")}
          </Button>
        </div>
        {#if recorded.error}
          <ErrorCallout message={recorded.error} />
        {/if}
        {#if recorded.loading && activityRows.length === 0}
          <LoadingNote label={tr("common.loading")} />
        {:else if activityRows.length === 0}
          <EmptyState
            size="inline"
            title={tr("ui.services.noGovernedActionHasRun")}
          />
        {:else}
          <ol class="space-y-2" data-testid="application-activity-list">
            {#each activityRows as row (row.id)}
              <li
                class="flex flex-wrap items-start gap-3 rounded-lg border border-border bg-card/60 p-3"
              >
                <Activity class="mt-0.5 h-4 w-4 shrink-0 text-primary" />
                <div class="min-w-0 flex-1">
                  <p class="text-sm font-medium">{row.title}</p>
                  <p class="text-xs text-muted-foreground">
                    {when(row.time)}
                    {#if row.session}
                      · {tr("ui.serviceDetail.activity.thisSession")}
                    {/if}
                  </p>
                  {#if row.detail}
                    <p class="mt-1 break-words text-xs text-muted-foreground">
                      {row.detail}
                    </p>
                  {/if}
                </div>
                <span
                  class="rounded-full border px-2 py-0.5 text-xs {stateTone(
                    row.state,
                  )}">{stateLabel(row.state)}</span
                >
              </li>
            {/each}
          </ol>
        {/if}
      </div>
    {:else}
      <div
        class="space-y-4"
        data-testid="application-panel-settings"
      >
        {#if application.components.length === 0}
          <EmptyState
            size="inline"
            title={tr("ui.serviceDetail.components.empty")}
          />
        {/if}
        {#each application.components as component (component.id)}
          {@const locked = serviceIsLocked(component.mutation_lock)}
          {@const job = tracker.jobs[component.id]}
          {@const managedHome = isManagedHomeAssistant(component)}
          {@const name = component.name || component.service_key}
          <article
            class="service-settings"
            data-testid="application-settings-component"
            data-service-id={component.id}
            aria-label={name}
          >
            {#if componentCount > 1 || name !== application.display_name}
              <h3 class="mb-1 text-sm font-semibold [overflow-wrap:anywhere]">
                <bdi>{name}</bdi>
              </h3>
            {/if}

            {#if managedHome}
              {#key `${component.server_id}:${component.id}:${locked}`}
                <ServiceHomeAssistantConnector
                  service={component}
                  disabled={locked || isActionActive(job)}
                  onsettled={reloadQuietly}
                />
              {/key}
            {/if}

            <details class="component-facts text-sm" open={locked || !managedHome}>
              <summary class="cursor-pointer font-medium">
                {tr("ui.servicesApplicationId.management")}
              </summary>
              {#if !managedHome}
                <p class="text-sm text-muted-foreground">
                  {tr("ui.services.mutationsRequireOwnerApprovalA")}
                </p>
              {/if}
              <div class="mt-2 flex flex-wrap items-center gap-2">
                <span class={locked ? "text-foreground" : "text-muted-foreground"}>
                  {locked
                    ? (serviceLockReason(component.mutation_lock) ??
                      tr("ui.serviceCardAdapter.locked"))
                    : tr("ui.serviceDetail.settings.unlocked")}
                </span>
                {#if locked && component.allowed_actions.includes("unfreeze")}
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={isActionActive(job)}
                    onclick={() =>
                      void requestComponentAction(component, "unfreeze")}
                    >{tr("ui.serviceDetail.settings.unlock")}</Button
                  >
                {:else if !locked && component.allowed_actions.includes("freeze")}
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={isActionActive(job)}
                    onclick={() =>
                      void requestComponentAction(component, "freeze")}
                    >{tr("ui.serviceDetail.settings.lock")}</Button
                  >
                {:else}
                  <p class="text-xs text-muted-foreground">
                    {tr("ui.serviceDetail.settings.lockUnavailable")}
                  </p>
                {/if}

                {#if component.management_state === "observed"}
                  <Button
                    variant="primary"
                    size="sm"
                    testId="stack-it-component"
                    disabled={!component.adoption?.preview_available}
                    onclick={() =>
                      (adoption = { service: component, release: false })}
                    >{tr("ui.services.stackIt")}</Button
                  >
                  {#if !component.adoption?.preview_available}
                    <p class="w-full text-xs text-muted-foreground">
                      {adoptionUnavailableReason(component.adoption)}
                    </p>
                  {/if}
                {/if}
                {#if component.adoption?.release_available}
                  <Button
                    variant="secondary"
                    size="sm"
                    onclick={() =>
                      (adoption = { service: component, release: true })}
                    >{tr("ui.services.releaseBinding")}</Button
                  >
                {/if}
              </div>
              {#if !managedHome}
                <p class="mt-3 font-mono text-xs text-muted-foreground [overflow-wrap:anywhere]">
                  <bdi dir="ltr">{component.service_key}</bdi>
                </p>
              {/if}
              <dl class="mt-4 grid gap-3 text-sm sm:grid-cols-2 lg:grid-cols-4">
                {#if component.role || !managedHome}
                  <div>
                    <dt class="text-muted-foreground">
                      {tr("ui.servicesApplicationId.role")}
                    </dt>
                    <dd>
                      {component.role
                        ? stateLabel(component.role)
                        : tr("ui.serviceDetail.settings.unclassified")}
                    </dd>
                  </div>
                {/if}
                {#if component.lifecycle || !managedHome}
                  <div>
                    <dt class="text-muted-foreground">
                      {tr("ui.servicesApplicationId.lifecycle")}
                    </dt>
                    <dd>
                      {component.lifecycle
                        ? stateLabel(component.lifecycle)
                        : tr("ui.common.unknown")}
                    </dd>
                  </div>
                {/if}
                {#if component.operational_impact || !managedHome}
                  <div>
                    <dt class="text-muted-foreground">
                      {tr("ui.servicesApplicationId.impact")}
                    </dt>
                    <dd>
                      {component.operational_impact
                        ? stateLabel(component.operational_impact)
                        : tr("ui.common.unknown")}
                    </dd>
                  </div>
                {/if}
                <div>
                  <dt class="text-muted-foreground">
                    {tr("ui.servicesApplicationId.source")}
                  </dt>
                  <dd>{component.source === "stackkits-inventory" ? "StackKits" : stateLabel(component.source)}</dd>
                </div>
              </dl>
            </details>
          </article>
        {/each}
        {#if removal}
          <!-- Danger zone last: removing the app removes its use case. -->
          <section
            class="flex flex-wrap items-center gap-3 pt-2"
            data-testid="application-remove"
          >
            <div class="min-w-0 flex-1">
              <h3 class="text-sm font-semibold">
                {tr("ui.services.removeTitle", {
                  name: application.display_name,
                })}
              </h3>
              <p class="text-xs text-muted-foreground">
                {removal.disabledReason ?? tr("ui.services.removeLead")}
              </p>
            </div>
            <span class="contents" data-testid="application-remove-start">
              <LinkButton
                href={removal.href ?? ""}
                disabled={!removal.href}
                variant="destructive"
                size="sm"
              >
                <Trash2 class="h-4 w-4" aria-hidden="true" />
                {tr("ui.services.remove")}
              </LinkButton>
            </span>
          </section>
        {/if}
      </div>
    {/if}
      {/snippet}
    </Tabs>
  {/if}
</div>

<style>
  .service-detail {
    container: service-detail / inline-size;
  }

  .service-settings {
    min-inline-size: 0;
    padding-block: 0.5rem;
    border-block-end: 1px solid var(--border);
  }

  .service-settings :global([data-testid="home-assistant-local"]) {
    border-block-end: 1px solid var(--border);
    padding-block-end: 1rem;
    margin-block-end: 0.5rem;
  }

  .component-facts summary {
    min-block-size: 44px;
    align-content: center;
  }

  .component-facts dd {
    overflow-wrap: anywhere;
  }

  /* Keep all five destinations in sight, including inside the narrow rail layout. */
  @container service-detail (max-width: 40rem) {
    .service-detail :global(.service-heading) {
      flex-flow: row-reverse nowrap;
      align-items: center;
      gap: 0.5rem;
      padding-block: 0 0.75rem;
    }
    .service-detail :global(.service-heading > div:first-child) {
      flex: 1;
      min-inline-size: 0;
      overflow-wrap: anywhere;
    }
    .service-detail :global(.service-heading .kx-page-header__actions) {
      flex: 0 0 auto;
      inline-size: auto;
    }
    .service-detail :global(.service-back) {
      inline-size: 44px;
      padding-inline: 0;
    }
    .service-back-label {
      display: none;
    }

    .service-detail :global(.service-sections > [role="tablist"]) {
      flex-wrap: wrap;
      gap: 0.125rem;
      mask-image: none;
    }

    .service-detail :global(.service-sections > [role="tablist"] > [role="tab"]) {
      flex: 1 0 auto;
      min-inline-size: 26%;
      background: transparent;
      max-inline-size: 100%;
      min-block-size: 2.75rem;
      padding-inline: 0.5rem;
      justify-content: center;
      white-space: normal;
      overflow-wrap: anywhere;
    }

    .service-detail :global(.service-sections > [role="tablist"] > [aria-selected="true"]) {
      background: var(--secondary);
      color: var(--foreground);
    }

    .service-detail :global(.service-back),
    .service-detail :global([data-testid="application-settings-component"] button) {
      min-block-size: 2.75rem;
      max-inline-size: 100%;
      white-space: normal;
      overflow-wrap: anywhere;
    }
  }
  @container service-detail (max-width: 20rem) {
    .service-detail :global(.service-heading) {
      padding-block-end: 0.25rem;
    }
    .service-detail :global(.service-heading h1) {
      font-size: 1.075rem;
      line-height: 1.2;
    }
    .service-detail :global(.service-sections) {
      gap: 0.5rem;
    }
    .service-detail :global(.service-sections > [role="tablist"] > [role="tab"]) {
      padding-inline: 0.25rem;
    }
    .service-settings {
      padding-block-start: 0;
    }
  }
</style>
