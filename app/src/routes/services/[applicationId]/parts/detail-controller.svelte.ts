import { page } from "$app/state";
import {
  listServiceRegistry,
  type ServiceRegistryPayload,
} from "#lib/api/registry.js";
import { getServerAccess, type ServerAccess } from "#lib/api/server-access.js";
import {
  getServiceApplication,
  type ApplicationVersionOffer,
  type CanonicalService,
  type ServiceApplication,
} from "#lib/api/services.js";
import { applicationEntryUrl } from "#lib/dashboard/homelab-model.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  serviceCardStatus,
  faultFromUpdate,
  serviceIsLocked,
  serviceOpenUrl,
  type GovernedServiceAction,
} from "#lib/service-card-adapter.js";
import {
  catalogDownloads,
  catalogLinks,
  containerTerminalTarget,
} from "#lib/services/application-access.js";
import {
  runApplicationAction,
  runApplicationVersionUpdate,
  runComponentAction,
  type ApplicationAction,
} from "#lib/services/application-actions.js";
import {
  applicationOwnership,
  applicationPlacement,
  applicationVersion,
  componentGrants,
  runtimePlacement,
} from "#lib/services/application-card.js";
import { applicationReading } from "#lib/services/application-reading.js";
import { applicationDatabases } from "#lib/services/database-move.js";
import {
  isActionActive,
  ServiceActionTracker,
} from "#lib/services/service-action-tracker.svelte.js";
import {
  loadInstalledUseCases,
  type InstalledUseCasesByStack,
} from "#lib/services/use-case-owner.js";
import { untrack } from "svelte";
import {
  buildAccessUrls,
  buildActivityRows,
  buildTerminalTargets,
  extractOwnVersion,
  isOwnApplicationOnly,
  isVersionUpdatable,
  parseTab,
  resolveApplicationRemoval,
  resolveRepairNotice,
  type ActivityRow,
  type AdoptionState,
  type ContainerTerminalTarget,
  type RecordedActivity,
  type TabId,
} from "./detail-helpers.js";
import {
  buildActionLines,
  buildComponentActions,
  buildHeroActions,
  adoptParamInLocation,
  consumeTerminalParamInLocation,
  replaceAdoptParamInLocation,
  fetchApplicationJobs,
  replaceLogComponentInLocation,
  replaceTabInLocation,
  resolveApplicationLogo,
  resolveConnectGuide,
  resolveLogComponent,
} from "./detail-projections.js";

export interface ApplicationDetailControllerOptions {
  getApplicationId: () => string;
  getTerminalFactsOn: () => boolean;
}

export class ApplicationDetailController {
  private readonly options: ApplicationDetailControllerOptions;
  private mounted = false;

  application = $state<ServiceApplication | null>(null);
  registry = $state<ServiceRegistryPayload | null>(null);
  loading = $state(true);
  loadError = $state<string | null>(null);
  actionError = $state<string | null>(null);
  tab = $state<TabId>(parseTab(page.url.searchParams.get("tab")));
  logComponentId = $state<string>(page.url.searchParams.get("component") ?? "");
  adoption = $state<AdoptionState | null>(null);
  /** Installed use cases of the application's StackKit, for "Remove". */
  installedUseCases = $state<InstalledUseCasesByStack | null>(null);
  serverAccess = $state<ServerAccess | null>(null);
  serverAccessLoading = $state(false);
  containerTerminal = $state<ContainerTerminalTarget | null>(null);
  recorded = $state<RecordedActivity>({
    loading: false,
    loaded: false,
    error: null,
    jobs: [],
  });

  readonly tracker = new ServiceActionTracker({
    refresh: () => this.reloadQuietly(),
    reading: (serviceId) =>
      applicationReading(this.application?.components ?? [], serviceId),
  });

  constructor(options: ApplicationDetailControllerOptions) {
    this.options = options;
  }

  readonly placementContext = $derived({
    servers: this.registry?.servers ?? [],
    kitDeployments: this.registry?.kit_deployments ?? [],
  });

  readonly registryServiceFor = (runtime: CanonicalService) =>
    this.registry?.services.find((service) => service.id === runtime.id);

  readonly placement = $derived(
    this.application
      ? applicationPlacement(
          this.application,
          this.placementContext,
          this.registryServiceFor,
        )
      : ("unknown" as const),
  );

  readonly ownVersion = $derived(extractOwnVersion(this.application));
  readonly ownApplicationOnly = $derived(
    isOwnApplicationOnly(this.application),
  );
  readonly removal = $derived(
    resolveApplicationRemoval(
      this.application,
      this.ownApplicationOnly,
      this.installedUseCases,
    ),
  );
  readonly version = $derived(
    this.application ? applicationVersion(this.application) : undefined,
  );
  /** The databases of this application, each with its own release line. */
  readonly databases = $derived(
    applicationDatabases(this.application?.components ?? []),
  );
  readonly actionLines = $derived(
    buildActionLines(this.application, this.tracker, this.actionError),
  );
  readonly server = $derived(
    this.registry?.servers.find(
      (candidate) => candidate.id === this.application?.server_id,
    ),
  );
  readonly stack = $derived(
    this.registry?.kit_deployments.find(
      (candidate) => candidate.id === this.application?.kit_deployment_id,
    ),
  );
  readonly logo = $derived(resolveApplicationLogo(this.application));
  readonly measuredStatus = $derived(
    this.application
      ? serviceCardStatus({ status: this.application.status })
      : ("unknown" as const),
  );
  readonly status = $derived(
    faultFromUpdate(this.measuredStatus, this.version)
      ? ("pending" as const)
      : this.measuredStatus,
  );
  readonly ownership = $derived(
    this.application
      ? applicationOwnership(this.application)
      : ("unknown" as const),
  );
  readonly lockedComponent = $derived(
    this.application?.components.find((component) =>
      serviceIsLocked(component.mutation_lock),
    ),
  );
  readonly logComponent = $derived(
    resolveLogComponent(this.application, this.logComponentId),
  );
  readonly baseOpenUrl = $derived(
    this.application ? serviceOpenUrl(this.application.access) : undefined,
  );
  readonly openUrl = $derived(
    this.application
      ? applicationEntryUrl(this.application.components, this.baseOpenUrl)
      : undefined,
  );
  readonly effectiveCatalog = $derived(
    this.application?.catalog ?? this.application?.components[0]?.catalog,
  );
  readonly keyLinks = $derived(
    catalogLinks(this.effectiveCatalog, this.application?.display_name),
  );
  readonly officialClients = $derived(catalogDownloads(this.effectiveCatalog));
  readonly connectGuide = $derived(
    resolveConnectGuide(
      this.application,
      this.baseOpenUrl,
      this.effectiveCatalog,
    ),
  );
  readonly terminalTargets = $derived(buildTerminalTargets(this.application));
  readonly terminalEnabled = $derived(
    Boolean(this.serverAccess?.application_terminal.available),
  );
  readonly repairNotice = $derived(resolveRepairNotice(this.application));
  readonly heroActions = $derived(
    buildHeroActions(this.application, this.tracker, {
      onLogs: (target) => {
        this.selectLogComponent(target.id);
        this.setTab("logs");
      },
      onRun: (action) => void this.requestApplicationAction(action),
      onAdopt: (target) => this.openAdoption(target, false),
    }),
  );
  readonly activityRows = $derived<ActivityRow[]>(
    buildActivityRows(
      this.application,
      this.recorded.jobs,
      this.tracker.history,
    ),
  );
  readonly logState = $derived(
    this.logComponent ? this.tracker.logs[this.logComponent.id] : undefined,
  );
  readonly logJob = $derived(
    this.logComponent ? this.tracker.jobs[this.logComponent.id] : undefined,
  );
  readonly accessUrls = $derived(buildAccessUrls(this.application));

  mount = (): (() => void) => {
    this.mounted = true;
    this.tracker.start();
    void this.load();
    const interval = setInterval(() => {
      if (this.tracker.hasActiveJobs() || this.tracker.hasConverging()) {
        void this.tracker.tick();
      }
    }, 3000);
    return () => {
      this.mounted = false;
      this.tracker.stop();
      clearInterval(interval);
    };
  };

  load = async (): Promise<void> => {
    this.loading = true;
    this.loadError = null;
    try {
      this.application = await getServiceApplication(
        this.options.getApplicationId(),
      );
      if (this.mounted) this.tracker.reconcileVerification();
    } catch (cause) {
      this.loadError =
        cause instanceof Error
          ? cause.message
          : tr("ui.servicesApplicationId.applicationDetailsCouldNotBe");
    } finally {
      this.loading = false;
    }
    // Stack, server and provider names are context, not the page's subject:
    // the page renders without them when the registry is unreachable.
    listServiceRegistry()
      .then((payload) => {
        if (this.mounted) this.registry = payload;
      })
      .catch(() => undefined);
    if (this.application?.kit_deployment_id) {
      loadInstalledUseCases([this.application.kit_deployment_id])
        .then((installed) => {
          if (this.mounted) this.installedUseCases = installed;
        })
        .catch(() => undefined);
    }
    if (this.mounted && this.application) this.openAdoptionFromLocation();
    if (this.application?.server_id) {
      this.serverAccessLoading = true;
      getServerAccess(this.application.server_id)
        .then((access) => {
          if (this.mounted) this.serverAccess = access;
        })
        .catch(() => {
          if (this.mounted) this.serverAccess = null;
        })
        .finally(() => {
          if (this.mounted) {
            this.serverAccessLoading = false;
            this.openTerminalFromLocation();
          }
        });
    }
  };

  /** Re-read the application after a mutation without blanking the page. */
  reloadQuietly = async (): Promise<void> => {
    try {
      const next = await getServiceApplication(this.options.getApplicationId());
      if (this.mounted) {
        this.application = next;
        this.tracker.reconcileVerification();
      }
    } catch {
      // Keep the last-known-good application; the next poll tries again.
    }
    if (this.mounted && this.recorded.loaded) void this.loadActivity();
  };

  setTab = (next: TabId): void => {
    this.tab = next;
    replaceTabInLocation(next);
  };

  selectLogComponent = (id: string): void => {
    this.logComponentId = id;
    replaceLogComponentInLocation(id);
  };

  // A container terminal is offered only where a session can open: the
  // server's application terminal and the container's own fact.
  terminalOpens = (component: CanonicalService): boolean =>
    this.options.getTerminalFactsOn()
      ? this.terminalEnabled && component.terminal?.available === true
      : this.terminalEnabled;

  openComponentTerminal = (component: CanonicalService): void => {
    const target = containerTerminalTarget(component);
    if (!target || !this.terminalOpens(component)) return;
    this.containerTerminal = {
      ...target,
      serverName: this.server?.name || target.serverId,
    };
  };

  openTerminalFromLocation = (): void => {
    if (!consumeTerminalParamInLocation()) return;
    const primary = this.terminalTargets[0];
    if (primary && this.terminalOpens(primary.component)) {
      this.containerTerminal = {
        serverId: primary.serverId,
        container: primary.container,
        serverName: this.server?.name || primary.serverId,
      };
    }
  };

  requestApplicationAction = async (
    action: ApplicationAction,
  ): Promise<void> => {
    if (!this.application) return;
    this.actionError = null;
    const error = await runApplicationAction(
      this.tracker,
      this.application,
      action,
    );
    if (error) this.actionError = error;
  };

  versionUpdatable = (offer: ApplicationVersionOffer): boolean =>
    isVersionUpdatable(this.application, offer);

  requestVersionUpdate = async (
    offer: ApplicationVersionOffer,
  ): Promise<void> => {
    if (!this.application) return;
    this.actionError = null;
    const error = await runApplicationVersionUpdate(
      this.tracker,
      this.application,
      offer,
    );
    if (error) this.actionError = error;
  };

  /** Collect one redacted log page for a component through the governed job. */
  fetchLogs = async (component: CanonicalService): Promise<void> => {
    this.actionError = null;
    await this.tracker.run(component, "logs");
  };

  requestComponentAction = async (
    component: CanonicalService,
    action: GovernedServiceAction,
  ): Promise<void> => {
    if (action === "logs") {
      this.selectLogComponent(component.id);
      this.setTab("logs");
      return;
    }
    this.actionError = null;
    const error = await runComponentAction(this.tracker, component, action);
    if (error) this.actionError = error;
  };

  componentActions = (component: CanonicalService) =>
    buildComponentActions(component, this.tracker, {
      onAction: (action) => void this.requestComponentAction(component, action),
      onAdopt: () => this.openAdoption(component, false),
    });

  componentPlacement = (component: CanonicalService) =>
    runtimePlacement(
      component,
      this.registryServiceFor(component),
      this.placementContext,
    );

  // Logs: fetch once when the tab opens on a component that can serve them.
  syncLogsOnTabOpen = (): void => {
    const component = this.logComponent;
    if (this.tab !== "logs" || !component) return;
    untrack(() => {
      if (
        componentGrants(component, "logs") &&
        !this.tracker.logs[component.id] &&
        !isActionActive(this.tracker.jobs[component.id])
      ) {
        void this.fetchLogs(component);
      }
    });
  };

  // Activity: load the recorded operations once when the tab first opens.
  syncActivityOnTabOpen = (): void => {
    if (this.tab !== "activity" || !this.application) return;
    untrack(() => {
      if (!this.recorded.loaded && !this.recorded.loading) {
        void this.loadActivity();
      }
    });
  };

  loadActivity = async (): Promise<void> => {
    if (!this.application) return;
    this.recorded = { ...this.recorded, loading: true, error: null };
    try {
      const jobs = await fetchApplicationJobs(this.application);
      this.recorded = { loading: false, loaded: true, error: null, jobs };
    } catch (cause) {
      this.recorded = {
        ...this.recorded,
        loading: false,
        loaded: true,
        error:
          cause instanceof Error
            ? cause.message
            : tr("ui.serviceDetail.activityLoadFailed"),
      };
    }
  };

  openAdoption = (service: CanonicalService, release: boolean): void => {
    this.adoption = { service, release };
    if (!release) replaceAdoptParamInLocation(service.id);
  };

  closeAdoption = (): void => {
    this.adoption = null;
    replaceAdoptParamInLocation(null);
  };

  openAdoptionFromLocation = (): void => {
    const id = adoptParamInLocation();
    if (!id) return;
    const target = this.application?.components.find(
      (component) =>
        component.id === id && component.adoption?.preview_available,
    );
    if (target) this.openAdoption(target, false);
    else replaceAdoptParamInLocation(null);
  };

  closeContainerTerminal = (): void => {
    this.containerTerminal = null;
  };
}

export function createApplicationDetailController(
  options: ApplicationDetailControllerOptions,
): ApplicationDetailController {
  return new ApplicationDetailController(options);
}
