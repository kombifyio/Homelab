<script lang="ts">
  import { untrack } from "svelte";
  import { goto } from "$app/navigation";
  import {
    ServiceDetailSheet,
    type ServiceCardAction,
    type ServiceDetailTab,
    type ServiceLabels,
    type ServiceStatusKind,
  } from "@kombiverselabs/ui/service";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import {
    BookOpen,
    CircleAlert,
    Download,
    ExternalLink,
    LifeBuoy,
    Sparkles,
    Store,
  } from "@lucide/svelte";
  import {
    formatDateTime,
    stateLabel,
    tr,
  } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import ApplicationDatabase from "#lib/components/services/ApplicationDatabase.svelte";
  import AutomaticUpdateHolds from "#lib/components/services/AutomaticUpdateHolds.svelte";
  import ConnectDevicesGuide from "./ConnectDevicesGuide.svelte";
  import AppLogoControl from "./AppLogoControl.svelte";
  import { companion } from "#lib/companion/ask.svelte.js";
  import type { CanonicalService } from "#lib/api/services.js";
  import {
    applicationEntryUrl,
    applicationOpenUrl,
    applicationState,
    serviceDisplayName,
  } from "#lib/dashboard/homelab-model.js";
  import {
    buildConnectDevicesConfig,
    catalogDownloads,
    catalogLinks,
  } from "#lib/services/application-access.js";
  import {
    actionLabel,
    applicationRunning,
    type AppAction,
    type AppActionId,
  } from "#lib/services/application-actions.js";
  import {
    componentGrants,
    isDatabaseUpdate,
    logsTarget,
  } from "#lib/services/application-card.js";
  import {
    applicationDatabases,
    isDatabaseMove,
  } from "#lib/services/database-move.js";
  import {
    actionFailed,
    actionState,
    isActionActive,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import { canonicalServiceLogoKey } from "#lib/application-logo.js";
  import {
    openServiceUrl,
    serviceCardLabels,
    serviceCardStatus,
    serviceCardUpdate,
    homeUpdateFirstText,
    serviceCardVersionNotice,
    serviceHealthLabel,
    serviceIsLocked,
    serviceLockReason,
  } from "#lib/service-card-adapter.js";
  import type { Snippet } from "svelte";

  /*
   * The one detail sheet of an application, on Brand's ServiceDetailSheet.
   * The Dashboard, the Apps page and the Services page (list and Placement
   * Board) open this same sheet, so an application shows the same facts and
   * offers the same actions everywhere:
   * - footer: Open, Restart, Start or Stop, Update, Terminal, Logs;
   * - Overview: facts, version and update, databases, address, holds,
   *   components, guides and links, connecting devices;
   * - Logs and Activity;
   * - Actions: back up and restore (Brand's block), lock, move, add to or take
   *   out of the homelab, remove.
   * Every action comes from one list (`applicationActions`); one the control
   * plane does not grant stays listed, disabled, with its reason.
   */
  interface Props {
    open: boolean;
    onclose: () => void;
    /** The component that speaks for the application. */
    service?: CanonicalService;
    members?: readonly CanonicalService[];
    /** Name of the server the application runs on. */
    nodeName?: string;
    tab?: ServiceDetailTab;
    tracker: ServiceActionTracker;
    /** The one action list of this application. */
    actions: readonly AppAction[];
    /** Overrides of the host (a move in progress changes status and meta). */
    status?: ServiceStatusKind;
    statusLabel?: string;
    meta?: string;
    /** The running operation as the host words it (a move, for example). */
    operationLabel?: string;
    applicationHref?: string;
    applicationLabel?: string;
    /** Shown when the control plane has no live row for the application. */
    fallback?: {
      name: string;
      facts: { label: string; value: string }[];
    };
    /** Extra rows of the Actions tab that only the host can offer. */
    operationsExtra?: Snippet;
  }

  let {
    open,
    onclose,
    service,
    members = service ? [service] : [],
    nodeName,
    tab = $bindable("overview"),
    tracker,
    actions,
    status,
    statusLabel,
    meta,
    operationLabel,
    applicationHref,
    applicationLabel,
    fallback,
    operationsExtra,
  }: Props = $props();

  const name = $derived(
    service ? serviceDisplayName(service) : (fallback?.name ?? ""),
  );
  const action = (id: AppActionId) => actions.find((entry) => entry.id === id);
  const appState = $derived(
    service ? applicationState(service, [...members]) : undefined,
  );
  const faulted = $derived(appState?.tone === "error");
  const url = $derived(applicationOpenUrl([...members]));
  const locked = $derived(
    members.some((member) => serviceIsLocked(member.mutation_lock)),
  );
  const lockReason = $derived(
    serviceLockReason(
      members.find((member) => serviceIsLocked(member.mutation_lock))
        ?.mutation_lock,
    ),
  );

  function measuredState(member: CanonicalService): string {
    return (
      [member.health?.state, member.observed_state]
        .map((value) => (value || "").trim().toLowerCase())
        .find(
          (value) =>
            value !== "" && value !== "unknown" && value !== "not-required",
        ) ?? ""
    );
  }
  function applicationHealthText(): string {
    if (!service) return stateLabel("unknown");
    const list = members.length > 0 ? members : [service];
    for (const member of list) {
      const state = (member.health?.state || "").trim().toLowerCase();
      if (["unhealthy", "error", "failed", "degraded"].includes(state)) {
        return stateLabel(state);
      }
    }
    for (const member of list) {
      if ((member.health?.state || "").trim().toLowerCase() === "starting") {
        return stateLabel("starting");
      }
    }
    for (const member of list) {
      if ((member.health?.state || "").trim().toLowerCase() === "healthy") {
        return stateLabel("healthy");
      }
    }
    return serviceHealthLabel(service.health, service.observed_state);
  }
  const headerStatus = $derived.by<ServiceStatusKind>(() => {
    if (status) return status;
    if (!service) return "unknown";
    const worst =
      members.find((member) =>
        ["error", "failed", "unhealthy", "degraded"].includes(
          measuredState(member),
        ),
      ) ?? service;
    return serviceCardStatus({ status: measuredState(worst) });
  });

  const labels = $derived<Partial<ServiceLabels>>({
    ...serviceCardLabels(),
    tabsLabel: tr("ui.serviceSheet.tabsLabel"),
    tabs: {
      overview: tr("ui.serviceSheet.tab.overview"),
      activity: tr("ui.serviceSheet.tab.activity"),
      logs: tr("ui.serviceSheet.tab.logs"),
      operations: tr("ui.serviceSheet.tab.operations"),
    },
    actionBarLabel: tr("ui.appSheet.actionBar"),
    allActions: tr("ui.appSheet.allActions"),
    openApplicationView: tr("ui.appSheet.fullDetails"),
    locked: tr("ui.appSheet.locked"),
    recoveryHeading: tr("ui.appSheet.recoveryHeading"),
    backupHint: tr("ui.appSheet.backupHint"),
    restoreHint: tr("ui.appSheet.restoreHint"),
    lastBackup: (when: string) => tr("ui.appSheet.lastBackup", { when }),
    actionStates: {
      needsApproval: tr("ui.appSheet.stateApproval"),
      executing: tr("ui.appSheet.stateWorking"),
      verifying: tr("ui.appSheet.stateChecking"),
    },
  });
  const sheetActionLabels = $derived<Partial<ServiceLabels>>({
    ...labels,
    actions: {
      ...(labels.actions as ServiceLabels["actions"]),
      backup: tr("ui.nodeRow.backupNow"),
      restore: tr("ui.appSheet.restore"),
    },
  });

  /** Brand renders back up and restore itself, from these two entries. */
  const recoveryActions = $derived<ServiceCardAction[]>(
    (["backup", "restore"] as const).flatMap((id) => {
      const entry = action(id);
      return entry
        ? [
            {
              id,
              state: entry.state === "ready" ? "needs_approval" : entry.state,
              disabledReason: entry.disabledReason,
              onSelect: entry.onSelect ? () => void entry.onSelect?.() : undefined,
            } satisfies ServiceCardAction,
          ]
        : [];
    }),
  );
  const lastBackup = $derived.by(() => {
    for (const member of members) {
      const at = member.provenance?.last_backup_at;
      if (typeof at === "string" && at) return formatDateTime(at);
    }
    return undefined;
  });

  // --- Overview --------------------------------------------------------
  // The component with an update waiting speaks for the application, so the
  // version row and the Update action agree for an app of several components.
  // A database speaks in its own row, also when the sheet opened on it.
  const appComponent = $derived(
    members.find(
      (member) =>
        member.version?.update_available && !isDatabaseUpdate(member.version),
    ) ??
      (service && !isDatabaseUpdate(service.version) && !service.version?.database
        ? service
        : members.find(
            (member) =>
              !isDatabaseUpdate(member.version) && !member.version?.database,
          )),
  );
  const version = $derived(appComponent?.version ?? undefined);
  const update = $derived(serviceCardUpdate(version));
  const databases = $derived(applicationDatabases(members));
  const versionNotice = $derived(serviceCardVersionNotice(version));
  const homeUpdateFirst = $derived(homeUpdateFirstText(version));
  const releaseNotes = $derived(
    version?.release_notes_url ?? version?.security_fix?.release_notes_url,
  );
  const guideLinks = $derived(
    service ? catalogLinks(service.catalog, name) : [],
  );
  const downloads = $derived(service ? catalogDownloads(service.catalog) : []);
  const connect = $derived(
    service
      ? buildConnectDevicesConfig({
          url,
          catalog: service.catalog,
          members,
          applicationKey: service.application_key,
        })
      : undefined,
  );
  const freshness = $derived(service?.placement?.freshness?.state ?? "");
  const holdsOn = $derived(
    Boolean(service?.server_id && service.target_kind === "server"),
  );

  function homelabMembership(state?: string): string {
    if (state === "managed") return tr("ui.serviceSheet.fact.homelabYes");
    if (state === "observed") return tr("ui.serviceSheet.fact.homelabNo");
    return tr("ui.common.unknown");
  }
  const LINK_ICON = {
    docs: BookOpen,
    vendor: Store,
    support: LifeBuoy,
  } as const;
  function linkLabel(link: { kind?: string; label?: string; href: string }) {
    if (link.label) return link.label;
    try {
      return new URL(link.href).host;
    } catch {
      return link.href;
    }
  }

  // --- Trouble ---------------------------------------------------------
  const failedJob = $derived(
    members
      .filter((member) => {
        const job = tracker.jobs[member.id];
        return !job || !isDatabaseMove(member, job);
      })
      .map((member) => tracker.jobs[member.id])
      .find((job) => actionFailed(job)),
  );
  const trouble = $derived.by(() => {
    if (!service) return undefined;
    if (failedJob) {
      return {
        line: tr("ui.appSheet.trouble.failed", {
          action: actionLabel(failedJob.action),
          app: name,
        }),
        detail: failedJob.detail,
      };
    }
    if (faulted) {
      return { line: tr("ui.appSheet.trouble.faulted", { app: name }), detail: undefined };
    }
    return undefined;
  });
  /**
   * The one fitting fix: restore when it can run, else restart. A restart the
   * server refused before it changed anything needs only the restart again.
   */
  const fix = $derived.by(() => {
    const usable = (entry?: AppAction) =>
      entry && entry.state !== "disabled" && entry.state !== "executing" && entry.state !== "verifying"
        ? entry
        : undefined;
    const restart = usable(action("restart"));
    if (failedJob?.reasonCode === "restart_plan_changed") return restart;
    return usable(action("restore")) ?? restart;
  });
  function askAi() {
    if (!trouble) return;
    companion.ask(
      tr("ui.appSheet.trouble.prompt", {
        app: name,
        server: nodeName || tr("ui.serviceSheet.notPlaced"),
        problem: [trouble.line, trouble.detail].filter(Boolean).join(" "),
      }),
    );
  }

  // --- Logs and activity -------------------------------------------------
  const logMembers = $derived(
    members.filter((member) => componentGrants(member, "logs")),
  );
  let chosenLog = $state<string | undefined>();
  const logComponent = $derived(
    logMembers.find((member) => member.id === chosenLog) ??
      (service ? logsTarget({ components: [...members], version: null }) : undefined),
  );
  const logState = $derived(logComponent ? tracker.logs[logComponent.id] : undefined);
  const logJob = $derived(logComponent ? tracker.jobs[logComponent.id] : undefined);

  async function fetchLogs() {
    if (!logComponent) return;
    await tracker.run(logComponent, "logs");
  }
  $effect(() => {
    const component = logComponent;
    if (tab !== "logs" || !component) return;
    untrack(() => {
      if (!tracker.logs[component.id] && !isActionActive(tracker.jobs[component.id])) {
        void fetchLogs();
      }
    });
  });

  const job = $derived(
    members
      .map((member) => tracker.jobs[member.id])
      .find((candidate) => candidate && candidate.action !== "logs"),
  );
  const sessionHistory = $derived(
    tracker.history
      .filter((entry) => members.some((member) => member.id === entry.serviceId))
      .slice(0, 8),
  );

  // --- Footer ------------------------------------------------------------
  const barIds = $derived<AppActionId[]>([
    "restart",
    applicationRunning(members) ? "stop" : "start",
    ...(update || action("update")?.state === "executing" || action("update")?.state === "verifying"
      ? (["update"] as AppActionId[])
      : []),
    "terminal",
    "logs",
  ]);
  const bar = $derived(
    barIds.flatMap((id) => {
      const entry = action(id);
      return entry ? [entry] : [];
    }),
  );
  const openAction = $derived(action("open"));

  function select(entry: AppAction) {
    if (entry.state === "disabled" || entry.busy) return;
    if (entry.id === "logs") {
      tab = "logs";
      return;
    }
    if (entry.onSelect) {
      void entry.onSelect();
      return;
    }
    if (entry.href) void goto(entry.href);
  }

  const rowIds: AppActionId[] = ["lock", "unlock", "move", "add", "takeout"];
  const rows = $derived(
    actions.filter(
      (entry) =>
        rowIds.includes(entry.id) && !(entry.id === "lock" && locked) && !(entry.id === "unlock" && !locked),
    ),
  );
  const removeAction = $derived(action("remove"));
</script>

{#snippet fact(label: string, value: string, verbatim = false)}
  <div class="flex items-baseline justify-between gap-4 py-2 text-sm">
    <dt class="text-muted-foreground">{label}</dt>
    <dd class="text-right font-medium text-foreground {verbatim ? '' : 'first-letter:uppercase'}">
      {value}
    </dd>
  </div>
{/snippet}

{#snippet actionRow(entry: AppAction)}
  <button
    type="button"
    class="app-sheet-row flex w-full items-start gap-3 py-2.5 text-left text-sm disabled:cursor-default disabled:opacity-60 {entry.destructive
      ? 'text-destructive'
      : 'text-foreground'}"
    disabled={entry.state === "disabled" || entry.busy}
    aria-busy={entry.busy ? "true" : undefined}
    data-testid={`app-sheet-action-${entry.id}`}
    data-action-state={entry.state}
    onclick={() => select(entry)}
  >
    <entry.icon class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
    <span class="min-w-0 flex-1">
      <span class="block font-medium">{entry.label}</span>
      {#if entry.disabledReason}
        <span class="block text-xs font-normal text-muted-foreground"
          >{entry.disabledReason}</span
        >
      {/if}
    </span>
  </button>
{/snippet}

<ServiceDetailSheet
  {open}
  {onclose}
  name={name || tr("ui.services.service")}
  meta={meta ?? nodeName}
  status={headerStatus}
  statusLabel={statusLabel ?? (appState?.label || undefined)}
  {locked}
  lockedReason={locked ? lockReason : undefined}
  {applicationHref}
  {applicationLabel}
  labels={sheetActionLabels}
  actions={recoveryActions}
  {lastBackup}
  bind:tab
>
  {#snippet overview()}
    <div class="flex flex-col gap-4" data-testid="app-sheet-overview">
      {#if trouble}
        <div
          class="flex flex-col gap-2 border-b border-border/60 pb-3"
          role="alert"
          data-testid="app-sheet-trouble"
        >
          <p class="flex items-start gap-2 text-sm font-medium text-destructive">
            <CircleAlert class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{trouble.line}</span>
          </p>
          {#if trouble.detail}
            <p class="pl-6 text-xs text-muted-foreground">{trouble.detail}</p>
          {/if}
          <div class="flex flex-wrap gap-2 pl-6">
            {#if fix}
              <Button
                variant="secondary"
                size="sm"
                testId="app-sheet-trouble-fix"
                onclick={() => select(fix)}>{fix.label}</Button
              >
            {/if}
            {#if companion.available}
              <Button
                variant="ghost"
                size="sm"
                testId="app-sheet-trouble-ask"
                onclick={askAi}
              >
                <Sparkles class="h-3.5 w-3.5" aria-hidden="true" />
                {tr("ui.appSheet.trouble.ask")}
              </Button>
            {/if}
          </div>
        </div>
      {/if}

      {#if service?.catalog?.summary}
        <p class="break-words text-sm text-foreground" data-testid="app-sheet-summary">
          {service.catalog.summary}
        </p>
      {/if}
      {#if service}
        <dl class="divide-y divide-border/60" data-testid="app-sheet-facts">
          {@render fact(tr("ui.serviceSheet.fact.status"), stateLabel(service.observed_state))}
          {#if service.desired_state && service.desired_state !== service.observed_state}
            {@render fact(tr("ui.serviceSheet.fact.expected"), stateLabel(service.desired_state))}
          {/if}
          {@render fact(tr("ui.serviceSheet.fact.health"), applicationHealthText())}
          {#if nodeName}
            {@render fact(tr("ui.serviceSheet.fact.server"), nodeName)}
          {/if}
          {@render fact(tr("ui.serviceSheet.fact.homelab"), homelabMembership(service.management_state))}
          {#if ["stale", "missing", "not_reported"].includes(freshness)}
            {@render fact(tr("ui.serviceSheet.fact.report"), stateLabel(freshness))}
          {/if}
          {#if update}
            {@render fact(
              tr("ui.appSheet.versionTitle"),
              tr("ui.serviceCards.update.stripPlain", { from: update.from, to: update.to }) +
                (update.message ? ` · ${update.message}` : ""),
              true,
            )}
          {:else if version?.current}
            {@render fact(
              tr("ui.appSheet.versionTitle"),
              homeUpdateFirst
                ? version.current
                : tr("ui.appSheet.versionUpToDate", { version: version.current }),
              true,
            )}
          {/if}
        </dl>
        {#if releaseNotes && update}
          <a
            class="inline-flex items-center gap-1.5 text-sm text-primary hover:underline"
            href={releaseNotes}
            target="_blank"
            rel="noopener noreferrer"
            data-testid="app-sheet-release-notes"
          >
            {tr("ui.appSheet.releaseNotes")}
            <ExternalLink class="h-3.5 w-3.5" aria-hidden="true" />
          </a>
        {/if}
        {#if homeUpdateFirst}
          <p class="text-xs text-muted-foreground" data-testid="app-sheet-home-update-first">
            {homeUpdateFirst}
          </p>
        {/if}
        {#if versionNotice}
          <p class="text-xs text-muted-foreground">{versionNotice}</p>
        {/if}
      {:else if fallback}
        <p class="text-sm text-muted-foreground">
          {tr("ui.services.noCanonicalRuntimeObservationYet")}
        </p>
        <dl class="divide-y divide-border/60" data-testid="app-sheet-facts">
          {#each fallback.facts as entry (entry.label)}
            {@render fact(entry.label, entry.value)}
          {/each}
        </dl>
      {/if}

      {#each databases as entry (entry.component.id)}
        <ApplicationDatabase {...entry} app={name} {members} {tracker} />
      {/each}

      {#if service && holdsOn}
        {#key `${service.id}:${service.server_id}`}
          <AutomaticUpdateHolds serviceId={service.id} {name} />
        {/key}
      {/if}

      <div class="flex items-center gap-2 border-t border-border/60 pt-3" data-testid="app-sheet-address">
        {#if url}
          <span class="min-w-0 flex-1 truncate font-mono text-xs text-foreground" title={url}>{url}</span>
          {#if action("copy")}
            <Button
              variant="ghost"
              size="sm"
              onclick={() => void action("copy")?.onSelect?.()}>{tr("ui.common.copy")}</Button
            >
          {/if}
        {:else}
          <span class="text-sm text-muted-foreground">{tr("ui.appSheet.reason.noAddress")}</span>
        {/if}
      </div>

      {#if members.length > 1}
        <div>
          <h3 class="mb-1 text-sm font-medium text-foreground">
            {tr("ui.services.components")}
          </h3>
          <div class="divide-y divide-border/60" data-testid="app-sheet-components">
            {#each members as component (component.id)}
              {@const healthy = ["healthy", "running"].includes(measuredState(component))}
              <div class="flex items-center gap-2.5 py-2">
                <span class="h-2 w-2 rounded-full {healthy ? 'bg-success' : 'bg-warning'}"></span>
                <span class="flex-1 truncate text-sm text-foreground">
                  {component.name || component.service_key}
                </span>
                <span class="text-xs text-muted-foreground">
                  {stateLabel(component.observed_state)} · {stateLabel(component.health?.state)}
                </span>
              </div>
            {/each}
          </div>
        </div>
      {/if}

      {#if guideLinks.length > 0 || downloads.length > 0}
        <div data-testid="app-sheet-guides">
          <h3 class="mb-1 text-sm font-medium text-foreground">
            {tr("ui.appSheet.guidesTitle")}
          </h3>
          <div class="divide-y divide-border/60">
            {#each guideLinks as link (link.href)}
              {@const Icon = LINK_ICON[link.kind as keyof typeof LINK_ICON] ?? ExternalLink}
              <a
                class="flex items-center gap-2.5 py-2 text-sm text-foreground hover:text-primary"
                href={link.href}
                target="_blank"
                rel="noopener noreferrer"
              >
                <Icon class="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                <span class="min-w-0 flex-1 truncate"
                  >{link.label ?? (link.kind === "docs" ? tr("ui.appSheet.docsLink") : linkLabel(link))}</span
                >
                <ExternalLink class="h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
              </a>
            {/each}
            {#each downloads as download (download.href)}
              <a
                class="flex items-center gap-2.5 py-2 text-sm text-foreground hover:text-primary"
                href={download.href}
                target="_blank"
                rel="noopener noreferrer"
              >
                <Download class="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                <span class="min-w-0 flex-1 truncate">{download.label}</span>
                <ExternalLink class="h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
              </a>
            {/each}
          </div>
        </div>
      {/if}

      {#if connect}
        <ConnectDevicesGuide {...connect} />
      {/if}
      {#if service}
        <AppLogoControl applicationKey={canonicalServiceLogoKey(service)} />
      {/if}
    </div>
  {/snippet}

  {#snippet activity()}
    <div class="flex flex-col gap-3" data-testid="app-sheet-activity">
      {#if job}
        <div
          class={actionState(job) === "pending_verification"
            ? "rounded-lg border border-warning/50 bg-warning/10 p-3 text-sm"
            : "border-b border-border/60 pb-3 text-sm"}
          role={actionFailed(job) ? "alert" : "status"}
        >
          <p class="font-medium text-foreground">
            {actionLabel(job.action)}: {stateLabel(actionState(job))}
            {#if job.converging}{tr("ui.services.verifying")}{/if}
          </p>
          {#if job.jobId}
            <p class="mt-1 font-mono text-xs text-muted-foreground">
              {tr("ui.services.jobId", { id: job.jobId })}
            </p>
          {/if}
          {#if job.detail}<p class="mt-1 text-muted-foreground">{job.detail}</p>{/if}
        </div>
      {:else}
        <p class="text-sm text-muted-foreground">{tr("ui.services.noGovernedActionHasRun")}</p>
      {/if}
      {#if operationLabel}
        <p class="text-xs text-muted-foreground">
          {tr("ui.services.operationValue", { value: operationLabel })}
        </p>
      {/if}
      {#if sessionHistory.length > 0}
        <div>
          <h3 class="mb-1 text-sm font-medium text-foreground">{tr("ui.appSheet.recentActions")}</h3>
          <ul class="divide-y divide-border/60">
            {#each sessionHistory as entry (entry.id)}
              <li class="flex items-baseline justify-between gap-3 py-2 text-sm">
                <span class="text-foreground">{actionLabel(entry.action)}</span>
                <span class="text-xs text-muted-foreground"
                  >{stateLabel(entry.state)} · {formatDateTime(entry.updatedAt, { timeStyle: "short" })}</span
                >
              </li>
            {/each}
          </ul>
        </div>
      {/if}
    </div>
  {/snippet}

  {#snippet logs()}
    <div class="flex flex-col gap-3" data-testid="app-sheet-logs">
      {#if !logComponent}
        <p class="text-sm text-muted-foreground">{tr("ui.appSheet.reason.noLogs")}</p>
      {:else}
        {#if logMembers.length > 1}
          <SegmentedControl
            items={logMembers.map((member) => ({
              value: member.id,
              label: member.name || member.service_key,
            }))}
            value={logComponent.id}
            label={tr("ui.appSheet.logComponent")}
            onchange={(next) => (chosenLog = next)}
          />
        {/if}
        <div class="flex items-center gap-2">
          <Button
            variant="secondary"
            size="sm"
            disabled={logState?.loading || isActionActive(logJob)}
            onclick={() => void fetchLogs()}
          >
            {logState ? tr("ui.services.refreshLogs") : tr("ui.services.fetchLogs")}
          </Button>
          {#if logState?.loading}
            <span class="text-xs text-muted-foreground">{tr("ui.appSheet.stateWorking")}</span>
          {/if}
        </div>
        {#if logState?.error}<ErrorCallout class="p-2 text-xs" message={logState.error} />{/if}
        {#if logState && logState.entries.length > 0}
          <ol class="max-h-72 space-y-1 overflow-auto font-mono text-[11px]">
            {#each logState.entries as entry, index (index)}
              <li class="border-b border-border/40 py-1">
                <time class="text-muted-foreground" datetime={entry.timestamp}>{entry.timestamp}</time>
                <pre class="whitespace-pre-wrap break-words text-foreground">{entry.message}</pre>
              </li>
            {/each}
          </ol>
          {#if logState.nextCursor}
            <Button
              variant="secondary"
              size="sm"
              disabled={logState?.loading || isActionActive(logJob)}
              onclick={() => tracker.loadMoreLogs(logComponent)}
              >{tr("ui.services.loadOlderLogs")}</Button
            >
          {/if}
        {:else if logState && !logState.loading && !logState.error}
          <p class="text-sm text-muted-foreground">{tr("ui.services.theLastLogPageWas")}</p>
        {/if}
      {/if}
    </div>
  {/snippet}

  {#snippet operations()}
    <div class="flex flex-col" data-testid="app-sheet-operations">
      <h3 class="mb-1 text-sm font-medium text-foreground">{tr("ui.serviceSheet.actionsTitle")}</h3>
      <div class="divide-y divide-border/60" data-testid="app-sheet-actions">
        {#each rows as entry (entry.id)}
          {@render actionRow(entry)}
        {/each}
        {#if operationsExtra}{@render operationsExtra()}{/if}
        {#if removeAction}
          {@render actionRow(removeAction)}
        {/if}
      </div>
      <p class="mt-3 text-xs text-muted-foreground">
        {tr("ui.services.mutationsRequireOwnerApprovalA")}
      </p>
    </div>
  {/snippet}

  {#snippet actionBar()}
    <div class="flex flex-col gap-1.5" data-testid="app-sheet-bar">
      <div class="flex flex-wrap gap-2">
        {#if openAction}
          <Button
            variant="primary"
            size="sm"
            disabled={openAction.state === "disabled"}
            testId="app-sheet-open"
            onclick={() => url &&
              openServiceUrl({ url: applicationEntryUrl(members, url) })}
          >
            <ExternalLink class="h-3.5 w-3.5" aria-hidden="true" />
            {openAction.label}
          </Button>
        {/if}
        {#each bar as entry (entry.id)}
          <Button
            variant="secondary"
            size="sm"
            disabled={entry.state === "disabled" || entry.busy}
            testId={`app-sheet-bar-${entry.id}`}
            onclick={() => select(entry)}
          >
            <entry.icon class="h-3.5 w-3.5" aria-hidden="true" />
            {entry.id === "logs" ? tr("ui.services.action.logs") : entry.label}
          </Button>
        {/each}
      </div>
      {#if openAction?.state === "disabled" && openAction.disabledReason}
        <p class="text-xs text-muted-foreground" data-testid="app-sheet-open-reason">
          {openAction.disabledReason}
        </p>
      {/if}
      <!-- A disabled action says why in text: a tooltip does not reach a
           disabled button, nor a phone. -->
      {#each bar.filter((entry) => entry.state === "disabled" && entry.disabledReason) as entry (entry.id)}
        <p class="text-xs text-muted-foreground" data-testid={`app-sheet-bar-reason-${entry.id}`}>
          <span class="font-medium text-foreground">{entry.label}:</span>
          {entry.disabledReason}
        </p>
      {/each}
    </div>
  {/snippet}
</ServiceDetailSheet>
