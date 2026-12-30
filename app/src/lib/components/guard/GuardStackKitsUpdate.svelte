<script lang="ts">
  import { getLocale, isMessageKey, tr, trn } from "#lib/i18n.svelte.js";
  import { ExternalLink, ShieldAlert } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import { homeChangesRefused } from "#lib/stores/features.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    getStackKitsUpdate,
    setStackKitsUpdateBehavior,
    type ApplicationUpdateWindow,
    type StackKitsUpdateBehavior,
    type StackKitsUpdateChange,
    type StackKitsUpdateView,
  } from "#lib/api/guard.js";
  import { runStackKitLifecycleOperation } from "#lib/api/stacks.js";
  import { getJob, streamJobProgress } from "#lib/api/jobs.js";

  // Homelab manages StackKits updates (D-2026-11-02-03): it proposes the
  // pending release with highlights for this server's use cases and starts it
  // by the owner's setting. The Guard runs the governed upgrade and verifies
  // it; after a failed one only what the server proved is said.

  interface Props {
    workerId: string;
    stackId?: string;
    agentId?: string;
    onChanged?: () => void | Promise<void>;
  }

  let { workerId, stackId, agentId, onChanged }: Props = $props();

  const TERMINAL = ["completed", "failed", "canceled", "cancelled"];
  const BEHAVIORS: StackKitsUpdateBehavior[] = [
    "ask",
    "automatic",
    "with_stackkits_releases",
  ];

  let view = $state<StackKitsUpdateView | null>(null);
  let loadError = $state<string | null>(null);
  let error = $state<string | null>(null);
  let savingBehavior = $state(false);
  let approving = $state(false);
  let job = $state<{
    id: string;
    state: string;
    progress: number;
    reason?: string;
  } | null>(null);
  let stopTracking: (() => void) | null = null;

  const proposal = $derived(view?.proposal);
  const started = $derived(
    view?.started && view.started.version === view.available
      ? view.started
      : undefined,
  );
  const securityNotice = $derived(
    view?.started?.trigger === "security" ? view.started : undefined,
  );
  const lastUpgrade = $derived(view?.last_upgrade);
  const running = $derived(job !== null && !TERMINAL.includes(job.state));
  // Homelab refuses with these codes before the server is asked to change
  // anything. Any other end without a recorded outcome leaves it open: after a
  // timeout or a lost connection the update may still be running.
  const REFUSED_BEFORE_CHANGE = [
    "service_stopped_by_owner",
    "stackkits_target_cli_not_installed",
    "stackkits_upgrade_service_stopped",
    "stackkits_upgrade_source_too_old",
    "stackkits_updates_on_hold",
    "stale_operations_digest",
    "upgrade_kit_unsupported",
  ];
  const unrecorded = $derived(
    job !== null &&
      TERMINAL.includes(job.state) &&
      job.state !== "completed" &&
      lastUpgrade?.job_id !== job.id,
  );
  const notRun = $derived(
    unrecorded && REFUSED_BEFORE_CHANGE.includes(job?.reason ?? ""),
  );
  // The home reached that release after all, for example on the server itself.
  const outdatedFailure = $derived(
    lastUpgrade?.outcome === "failed" &&
      view?.installed === lastUpgrade.version,
  );
  const upgraded = $derived(
    lastUpgrade?.outcome === "succeeded" &&
      lastUpgrade.version === proposal?.available,
  );
  const canApprove = $derived(
    Boolean(proposal && stackId && agentId) && !running && !approving,
  );
  // An update that brings a security fix for this server needs no plan.
  const updateRefused = $derived(
    $homeChangesRefused === "owner_decides" ||
      ($homeChangesRefused === "plan_required" &&
        !view?.without_plan),
  );
  const changelogUrl = $derived(
    proposal?.changelog_url || view?.changelog_url || "",
  );

  // Only what the server proved: a return is named only when it confirmed it.
  function failedText(
    upgrade: NonNullable<StackKitsUpdateView["last_upgrade"]>,
    installed: string | undefined,
  ): string {
    const version = upgrade.version;
    if (installed && upgrade.home === "returned_with_data")
      return tr("guard.updates.returnedWithData", { version, installed });
    if (installed && upgrade.home === "returned")
      return tr("guard.updates.returned", { version, installed });
    if (installed && upgrade.home === "unchanged")
      return tr("guard.updates.notRun", { installed });
    if (upgrade.home === "unfinished")
      return tr("guard.updates.unfinished", { version });
    return tr("guard.updates.failed", { version });
  }

  async function load() {
    try {
      view = await getStackKitsUpdate(workerId);
      loadError = null;
      // Follow the update Homelab started only while nothing else is
      // tracked; an owner's later Approve job is not replaced by it.
      const jobId = started?.job_id;
      if (jobId && job === null) track(jobId);
    } catch (cause) {
      loadError = parseApiError(cause).message;
    }
  }

  $effect(() => {
    void workerId;
    void load();
    return () => stopTracking?.();
  });

  function track(id: string) {
    stopTracking?.();
    job = { id, state: "pending", progress: 0 };
    let poll: ReturnType<typeof setInterval> | null = null;
    let closed = false;
    const close = () => {
      closed = true;
      closeStream();
      if (poll) clearInterval(poll);
    };
    const read = async () => {
      if (closed) return;
      try {
        const detail = await getJob(id);
        if (closed) return;
        job = {
          id,
          state: detail.state,
          progress: detail.progress ?? 0,
          reason: detail.reason_code,
        };
        if (TERMINAL.includes(detail.state)) {
          close();
          await load();
          await onChanged?.();
        }
      } catch (cause) {
        error = parseApiError(cause).message;
      }
    };
    const closeStream = streamJobProgress(id, {
      onEvent: () => void read(),
      onFallback: () => {
        if (!closed && !poll) poll = setInterval(() => void read(), 3_000);
      },
    });
    stopTracking = close;
    void read();
  }

  // Hours the owner is choosing; nothing applies before Save.
  let draftWindow = $state<ApplicationUpdateWindow | null>(null);
  // The last saved hours, offered again after they were switched off.
  let previousWindow: ApplicationUpdateWindow | undefined;
  const appWindow = $derived(draftWindow ?? view?.application_window);

  // Every night in this browser's time zone, as the first choice of hours.
  function nightWindow(): ApplicationUpdateWindow {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone ?? "";
    return {
      days: [1, 2, 3, 4, 5, 6, 7],
      start: "03:00",
      end: "05:00",
      time_zone: zone.includes("/") ? zone : "UTC",
    };
  }

  function windowDays(days: number[]): string {
    if (days.length === 7) return tr("guard.updates.apps.daily");
    // 2024-01-01 was a Monday, ISO weekday 1.
    return days
      .map((day) =>
        new Intl.DateTimeFormat(getLocale(), {
          weekday: "short",
          timeZone: "UTC",
        }).format(Date.UTC(2024, 0, day)),
      )
      .join(", ");
  }

  function chooseBehavior(behavior: StackKitsUpdateBehavior) {
    if (!view || view.behavior === behavior) return;
    void save(behavior);
  }

  // Without hours, apps are updated at once at any time of day.
  function switchHours(on: boolean) {
    if (on) draftWindow = previousWindow ?? nightWindow();
    else if (view?.application_window) void save("automatic");
    else draftWindow = null;
  }

  function stored(
    behavior: StackKitsUpdateBehavior,
    wanted?: ApplicationUpdateWindow,
  ): boolean {
    const saved = view?.application_window;
    if (view?.behavior !== behavior || !saved !== !wanted) return false;
    return (
      !saved ||
      !wanted ||
      (saved.start === wanted.start &&
        saved.end === wanted.end &&
        saved.time_zone === wanted.time_zone &&
        saved.days.join() === wanted.days.join())
    );
  }

  async function save(
    behavior: StackKitsUpdateBehavior,
    applicationWindow?: ApplicationUpdateWindow,
  ) {
    if (savingBehavior) return;
    savingBehavior = true;
    error = null;
    const replaced = view?.application_window;
    try {
      view = await setStackKitsUpdateBehavior(
        workerId,
        behavior,
        applicationWindow,
      );
      previousWindow = applicationWindow ?? replaced ?? previousWindow;
      draftWindow = null;
      const jobId = started?.job_id;
      if (jobId && job === null) track(jobId);
    } catch (cause) {
      // The answer may have been lost after the setting was stored.
      await load();
      if (stored(behavior, applicationWindow)) {
        previousWindow = applicationWindow ?? replaced ?? previousWindow;
        draftWindow = null;
      } else error = parseApiError(cause).message;
    } finally {
      savingBehavior = false;
    }
  }

  async function approve() {
    if (!proposal || !stackId || !agentId || !canApprove) return;
    approving = true;
    error = null;
    try {
      // The existing typed lifecycle operation: the governed upgrade to the
      // published release, run by the Guard on the server's installed CLI.
      const accepted = await runStackKitLifecycleOperation(stackId, {
        operation: "upgrade",
        agent_id: agentId,
        owner_approved: true,
        target_release: proposal.available,
      });
      track(accepted.job_id);
    } catch (cause) {
      error = parseApiError(cause).message;
    } finally {
      approving = false;
    }
  }

  function kindLabel(change: StackKitsUpdateChange): string {
    const key = `guard.updates.kind.${change.kind}`;
    return isMessageKey(key) ? tr(key) : change.kind;
  }
</script>

{#snippet changeList(changes: StackKitsUpdateChange[], testId: string)}
  <ul class="mt-1.5 flex flex-col gap-1.5" data-testid={testId}>
    {#each changes as change, index (change.version + index)}
      <li class="flex items-start gap-2 text-xs leading-relaxed">
        <span
          class="mt-px shrink-0 rounded px-1.5 py-px text-[10px] font-semibold uppercase tracking-wide {change.kind ===
          'security'
            ? 'bg-warning/15 text-warning'
            : 'bg-muted text-muted-foreground'}">{kindLabel(change)}</span
        >
        <span class="min-w-0 text-foreground">{change.text}</span>
      </li>
    {/each}
  </ul>
{/snippet}

{#if view || loadError}
  <section
    class="rounded-lg border border-border bg-muted/20 p-4"
    aria-labelledby="guard-updates-title"
    data-testid="guard-stackkits-update"
    data-behavior={view?.behavior ?? ""}
    data-available={view?.available ?? ""}
  >
    <div class="flex flex-wrap items-baseline justify-between gap-2">
      <h3
        id="guard-updates-title"
        class="text-sm font-semibold text-foreground"
      >
        {tr("guard.updates.title")}
      </h3>
      {#if view?.installed}
        <span
          class="font-mono text-xs text-muted-foreground"
          data-testid="guard-updates-installed"
        >
          {tr("guard.updates.runs", { version: view.installed })}
        </span>
      {/if}
    </div>

    {#if loadError}
      <p class="mt-2 text-xs text-destructive" role="alert">
        {tr("guard.updates.loadFailed")}
      </p>
    {/if}

    {#if view}
      <div
        class="mt-3 grid gap-x-6 gap-y-2 border-t border-border pt-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center"
      >
        <div class="min-w-0">
          <p class="text-sm font-medium text-foreground">
            {tr("guard.updates.behavior.label")}
          </p>
          <p class="text-xs text-muted-foreground">
            {tr("guard.updates.behavior.hint")}
          </p>
        </div>
        <div
          class="inline-flex rounded-md border border-border bg-background p-0.5"
          role="radiogroup"
          aria-label={tr("guard.updates.behavior.label")}
          data-testid="guard-updates-behavior"
        >
          {#each BEHAVIORS as behavior (behavior)}
            <button
              type="button"
              role="radio"
              aria-checked={view.behavior === behavior}
              disabled={savingBehavior ||
                (behavior === "automatic" && Boolean($homeChangesRefused))}
              class="rounded px-3 py-1.5 text-xs font-medium transition-colors disabled:opacity-50 {view.behavior ===
              behavior
                ? 'bg-primary text-primary-foreground'
                : 'text-muted-foreground hover:text-foreground'}"
              data-testid="guard-updates-behavior-{behavior}"
              onclick={() => chooseBehavior(behavior)}
            >
              {tr(`guard.updates.behavior.${behavior}`)}
            </button>
          {/each}
        </div>
      </div>
      <HomeChangeNote
        class="mt-2 text-xs"
        planText={tr("guard.updates.automaticNeedsPlan")}
      />

      {#if view.behavior === "automatic"}
        <div
          class="mt-3 border-t border-border pt-3"
          data-testid="guard-updates-apps"
          data-window={view.application_window
            ? `${view.application_window.start}-${view.application_window.end}`
            : ""}
        >
          <div
            class="flex flex-wrap items-center justify-between gap-x-6 gap-y-2"
          >
            <div class="min-w-0 flex-1 basis-60">
              <label
                for="guard-updates-apps-switch"
                class="text-sm font-medium text-foreground"
              >
                {tr("guard.updates.apps.label")}
              </label>
              <p class="text-xs text-muted-foreground">
                {view.application_window
                  ? tr("guard.updates.apps.hintHours")
                  : tr("guard.updates.apps.hint")}
              </p>
            </div>
            <Switch
              id="guard-updates-apps-switch"
              testId="guard-updates-apps-switch"
              checked={Boolean(appWindow)}
              disabled={savingBehavior || Boolean($homeChangesRefused)}
              onchange={switchHours}
              onText={tr("switch.on")}
              offText={tr("switch.off")}
            />
          </div>
          {#if appWindow}
            <div class="mt-2 flex flex-wrap items-center gap-2">
              {#each ["start", "end"] as const as edge (edge)}
                <input
                  type="time"
                  required
                  value={appWindow[edge]}
                  disabled={savingBehavior || Boolean($homeChangesRefused)}
                  aria-label={tr(`guard.updates.apps.${edge}`)}
                  class="rounded-md border border-border bg-background px-2 py-1.5 text-xs text-foreground"
                  data-testid="guard-updates-apps-{edge}"
                  oninput={(event) =>
                    (draftWindow = {
                      ...appWindow,
                      [edge]: event.currentTarget.value,
                    })}
                />
              {/each}
              <span class="text-xs text-muted-foreground">
                {windowDays(appWindow.days)} · {appWindow.time_zone}
              </span>
              {#if draftWindow}
                {@const draft = draftWindow}
                <Button
                  variant="primary"
                  size="sm"
                  testId="guard-updates-apps-save"
                  disabled={savingBehavior ||
                    !draft.start ||
                    !draft.end ||
                    draft.start === draft.end}
                  onclick={() => void save("automatic", $state.snapshot(draft))}
                >
                  {tr("common.save")}
                </Button>
              {/if}
            </div>
          {/if}
        </div>
      {/if}

      {#if securityNotice}
        <div
          class="mt-3 flex gap-2 rounded-md border border-warning/40 bg-warning/5 p-3"
          role="status"
          data-testid="guard-updates-security-notice"
        >
          <ShieldAlert
            class="mt-0.5 h-4 w-4 shrink-0 text-warning"
            aria-hidden="true"
          />
          <div class="min-w-0 text-xs">
            <p class="font-medium text-foreground">
              {tr("guard.updates.security.applied", {
                version: securityNotice.version,
              })}
            </p>
            {#if securityNotice.patched?.length}
              <ul class="mt-1 list-disc ps-4 text-muted-foreground">
                {#each securityNotice.patched as note, index (index)}
                  <li>
                    {#if note.app}<span class="font-mono text-foreground"
                        >{note.app}</span
                      >:{" "}
                    {/if}{note.text}
                  </li>
                {/each}
              </ul>
            {/if}
            {#if changelogUrl}
              <a
                class="mt-1 inline-flex items-center gap-1 text-primary hover:underline"
                href={changelogUrl}
                target="_blank"
                rel="noopener noreferrer"
                data-testid="guard-updates-security-changelog"
              >
                {tr("guard.updates.changelog")}
                <ExternalLink class="h-3 w-3" aria-hidden="true" />
              </a>
            {/if}
          </div>
        </div>
      {/if}

      {#if proposal}
        <div
          class="mt-3 rounded-md border border-border bg-background p-3"
          data-testid="guard-updates-proposal"
          data-security={proposal.security?.affects_node ? "true" : "false"}
        >
          <div class="flex flex-wrap items-center gap-2">
            <p class="text-sm font-semibold text-foreground">
              {tr("guard.updates.available", { version: proposal.available })}
            </p>
            {#if proposal.security?.affects_node}
              <span
                class="rounded bg-warning/15 px-1.5 py-px text-[10px] font-semibold uppercase tracking-wide text-warning"
                data-testid="guard-updates-security-badge"
                >{tr("guard.updates.security.badge")}</span
              >
            {/if}
          </div>

          {#if proposal.highlights.length > 0}
            <div class="mt-2 grid gap-3 md:grid-cols-2">
              {#each proposal.highlights as highlight (highlight.use_case_id)}
                <div
                  class="min-w-0"
                  data-testid="guard-updates-highlight"
                  data-use-case={highlight.use_case_id}
                >
                  <p class="text-xs font-semibold text-foreground">
                    {tr("guard.updates.forUseCase", {
                      name: highlight.use_case_title,
                    })}
                  </p>
                  {@render changeList(
                    highlight.changes,
                    "guard-updates-highlight-changes",
                  )}
                </div>
              {/each}
            </div>
          {/if}

          {#if proposal.security && proposal.security.changes.length > 0 && proposal.highlights.length === 0}
            {@render changeList(
              proposal.security.changes,
              "guard-updates-security-changes",
            )}
          {/if}

          {#if proposal.other_changes.length > 0}
            <p class="mt-3 text-xs font-semibold text-muted-foreground">
              {tr("guard.updates.other")}
            </p>
            {@render changeList(proposal.other_changes, "guard-updates-other")}
            {#if proposal.other_changes_total > proposal.other_changes.length}
              <p class="mt-1 text-xs text-muted-foreground">
                {trn(
                  "guard.updates.more",
                  proposal.other_changes_total - proposal.other_changes.length,
                )}
              </p>
            {/if}
          {:else if proposal.highlights.length === 0 && !proposal.security}
            <p class="mt-2 text-xs text-muted-foreground">
              {tr("guard.updates.noNotes")}
            </p>
          {/if}

          <div
            class="mt-3 flex flex-wrap items-center justify-between gap-3 border-t border-border pt-3"
          >
            {#if changelogUrl}
              <a
                class="inline-flex items-center gap-1 text-xs font-medium text-primary hover:underline"
                href={changelogUrl}
                target="_blank"
                rel="noopener noreferrer"
                data-testid="guard-updates-changelog"
              >
                {tr("guard.updates.changelog")}
                <ExternalLink class="h-3 w-3" aria-hidden="true" />
              </a>
            {/if}
            {#if running && job}
              <p
                class="text-xs text-foreground"
                role="status"
                data-testid="guard-updates-progress"
                data-job-id={job.id}
              >
                {tr("guard.updates.running", {
                  version: proposal.available,
                  progress: Math.round(job.progress),
                })}
              </p>
            {:else if started?.job_id && !job}
              <p class="text-xs text-muted-foreground">
                {tr(`guard.updates.started.${started.trigger}`)}
              </p>
            {:else if !upgraded && updateRefused}
              <HomeChangeNote class="text-xs" />
            {:else if !upgraded}
              <div class="flex items-center gap-3">
                <p
                  class="hidden max-w-xs text-xs text-muted-foreground md:block"
                >
                  {tr("guard.updates.approveHint")}
                </p>
                <Button
                  variant="primary"
                  size="sm"
                  testId="guard-updates-approve"
                  disabled={!canApprove}
                  onclick={() => void approve()}
                >
                  {tr("guard.updates.approve")}
                </Button>
              </div>
            {/if}
          </div>
        </div>
      {:else if view.installed && lastUpgrade?.outcome !== "failed"}
        <p
          class="mt-3 text-xs text-muted-foreground"
          data-testid="guard-updates-version"
        >
          {#if view.newest === view.installed}
            {tr("guard.updates.current", { version: view.installed })}
          {:else if view.newest}
            {tr("guard.updates.notOffered", {
              version: view.installed,
              newest: view.newest,
            })}
          {:else}
            {tr("guard.updates.runsOnly", { version: view.installed })}
          {/if}
        </p>
      {/if}

      {#if unrecorded && !running}
        <p
          class="mt-2 text-xs text-destructive"
          role="status"
          data-testid="guard-updates-not-run"
        >
          {notRun
            ? tr("guard.updates.notRun", { installed: view.installed ?? "" })
            : tr("guard.updates.failed", {
                version: view.available ?? proposal?.available ?? "",
              })}
        </p>
      {/if}

      {#if lastUpgrade && !running && !unrecorded && !outdatedFailure}
        <p
          class="mt-2 text-xs {lastUpgrade.outcome === 'failed' &&
          !(lastUpgrade.home ?? '').startsWith('returned')
            ? 'text-destructive'
            : 'text-foreground'}"
          data-testid="guard-updates-outcome"
          data-outcome={lastUpgrade.outcome}
        >
          {#if lastUpgrade.outcome === "failed"}
            {failedText(lastUpgrade, view.installed)}
          {:else if view.installed !== lastUpgrade.version}
            {tr("guard.updates.succeeded", { version: lastUpgrade.version })}
          {/if}
        </p>
      {/if}

      {#if error}
        <p class="mt-2 text-xs text-destructive" role="alert">{error}</p>
      {/if}
    {/if}
  </section>
{/if}
