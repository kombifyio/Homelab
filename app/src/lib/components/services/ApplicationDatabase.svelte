<script lang="ts">
  import { untrack } from "svelte";
  import { Loader2 } from "@lucide/svelte";
  import { formatDate, tr } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { listJobs } from "#lib/api/jobs.js";
  import type {
    ApplicationUpdateOutcome,
    CanonicalService,
    DatabaseVersionFact,
  } from "#lib/api/services.js";
  import { homeUpdateFirstText, recommendationText } from "#lib/service-card-adapter.js";
  import {
    componentGrants,
    isDatabaseUpdate,
  } from "#lib/services/application-card.js";
  import {
    acceptDatabaseMove,
    databaseMoveProgress,
    databaseMoveResult,
    databaseVersion,
    isDatabaseMove,
    openDatabaseMove,
    recordedDatabaseMoves,
    returnDatabaseMove,
    runDatabaseMove,
    runningDatabaseMove,
    type DatabaseMoveResult,
  } from "#lib/services/database-move.js";
  import {
    isActionTerminal,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";

  /*
   * One database or cache an application runs on: its version, how long that
   * is maintained, and the newer versions with kombify's recommendation. The
   * owner switches to one here, and accepts it or returns to the old one here.
   */
  interface Props {
    component: CanonicalService;
    database: DatabaseVersionFact;
    /** Name of the application that uses the database. */
    app: string;
    /** Every component of the application: one change runs at a time. */
    members: readonly CanonicalService[];
    tracker: ServiceActionTracker;
  }
  let { component, database, app, members, tracker }: Props = $props();

  const id = $derived(component.id);
  const tracked = $derived(tracker.jobs[id]);
  const job = $derived(
    tracked && isDatabaseMove(component, tracked) ? tracked : undefined,
  );
  const running = $derived(job && !isActionTerminal(job.state) ? job : undefined);
  const active = $derived(running !== undefined);
  const guided = $derived(
    database.guided_move === true && component.management_state === "managed",
  );
  const busy = $derived(
    members.some((member) => {
      const other = tracker.jobs[member.id];
      return other !== undefined && !isActionTerminal(other.state);
    }),
  );

  let recorded = $state<ApplicationUpdateOutcome[]>([]);
  let retry = $state(0);
  // A finished move is read back once more, so what is still open stays known
  // after the next action or a reload.
  const settled = $derived(job && !active ? job.jobId : "");
  $effect(() => {
    void settled;
    void retry;
    const serviceId = id;
    if (!guided || active) return;
    let current = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    untrack(() =>
      listJobs({
        kitDeploymentId: component.kit_deployment_id,
        serviceId,
        type: "stackkit_lifecycle",
        limit: 25,
      }),
    )
      .then((result) => {
        if (!current) return;
        const moves = recordedDatabaseMoves(result.items, serviceId);
        recorded = moves.flatMap((move) => move.outcome ?? []);
        const move = runningDatabaseMove(moves);
        if (move) tracker.follow(component, move.action, move.job, move.update);
      })
      .catch(() => {
        if (current) timer = setTimeout(() => (retry += 1), 15_000);
      });
    return () => {
      current = false;
      clearTimeout(timer);
    };
  });

  const open = $derived(
    running ? undefined : openDatabaseMove([job?.applicationOutcome, ...recorded]),
  );
  const result = $derived.by<DatabaseMoveResult | undefined>(() => {
    if (running) return undefined;
    const outcome = job ? job.applicationOutcome : open?.outcome;
    if (outcome) {
      return databaseMoveResult(outcome, { name: database.name, app, job });
    }
    return job?.detail ? { tone: "error", lines: [job.detail] } : undefined;
  });
  const movable = $derived(
    isDatabaseUpdate(component.version) && componentGrants(component, "update"),
  );
  const TONES = {
    neutral: "border-border/70 bg-muted/25",
    warning: "border-warning/50 bg-warning/10",
    error: "border-destructive/50 bg-destructive/10",
  } as const;
</script>

<div
  class="border-t border-border pt-3 text-sm"
  data-testid="application-database"
>
  <h3 class="text-sm font-normal text-muted-foreground">
    {tr("ui.serviceDetail.version.database")}
  </h3>
  <p class="flex flex-wrap items-baseline gap-x-2">
    <span class="font-mono">{database.name} {databaseVersion(database.current)}</span>
    {#if database.supported_until}
      {@const ended = Date.parse(database.supported_until) < Date.now()}
      <span class="text-xs {ended ? 'text-warning' : 'text-muted-foreground'}"
        >{tr(
          ended
            ? "ui.serviceDetail.version.supportEnded"
            : "ui.serviceDetail.version.supportedUntil",
          { date: formatDate(database.supported_until) },
        )}</span
      >
    {/if}
  </p>

  {#if running}
    <div
      class="mt-2 flex items-start gap-2 rounded-lg border p-3 text-xs {TONES.neutral}"
      role="status"
      aria-busy="true"
      data-testid="database-move-status"
    >
      <Loader2 class="mt-0.5 h-3.5 w-3.5 shrink-0 animate-spin" aria-hidden="true" />
      <div>
        <p class="font-medium text-foreground">{databaseMoveProgress(running)}</p>
        {#if running.action === "update"}
          <p class="mt-1 text-muted-foreground">
            {tr("ui.serviceDetail.database.switchingHint")}
          </p>
        {/if}
      </div>
    </div>
  {:else if result || open}
    <div
      class="mt-2 rounded-lg border p-3 text-xs {TONES[result?.tone ?? 'neutral']}"
      role={result?.tone === "error" ? "alert" : "status"}
      data-testid="database-move-status"
      data-outcome={job ? job.applicationOutcome?.result : open?.outcome.result}
    >
      {#each result?.lines ?? [] as line, index (index)}
        <p class={index === 0 ? "font-medium text-foreground" : "mt-1 text-muted-foreground"}>
          {line}
        </p>
      {/each}
      {#if open}
        {@const move = open}
        <div class="mt-3 flex flex-wrap gap-2">
          {#if move.outcome.next_actions?.includes("accept_update")}
            <Button
              variant="primary"
              size="sm"
              disabled={busy}
              testId="database-move-accept"
              onclick={() => void acceptDatabaseMove(tracker, component, move)}
              >{tr("ui.services.action.accept_update")}</Button
            >
          {/if}
          {#if move.outcome.next_actions?.includes("rollback_update")}
            <Button
              variant="secondary"
              size="sm"
              disabled={busy}
              testId="database-move-return"
              onclick={() => void returnDatabaseMove(tracker, component, app, move)}
              >{tr(
                move.outcome.result === "rollback_failed"
                  ? "ui.serviceDetail.database.returnAgain"
                  : "ui.services.action.rollback_update",
              )}</Button
            >
          {/if}
        </div>
      {/if}
    </div>
  {/if}

  {#if database.newer_versions && !running && !open}
    <ul class="mt-2 flex flex-col gap-1 text-xs">
      {#each database.newer_versions as offer (offer.version)}
        <li class="flex items-center gap-2">
          <span class="font-mono">{databaseVersion(offer.version)}</span>
          <span class="min-w-0 flex-1 text-muted-foreground"
            >{recommendationText(offer.recommendation)}</span
          >
          {#if movable && offer.digest}
            <span class="shrink-0">
              <Button
                size="sm"
                disabled={busy}
                testId="database-move-start"
                onclick={() => void runDatabaseMove(tracker, component, app, offer)}
                >{tr("ui.serviceDetail.database.switchTo", {
                  version: databaseVersion(offer.version),
                })}</Button
              >
            </span>
          {/if}
        </li>
      {/each}
    </ul>
  {:else if homeUpdateFirstText(component.version) && !running && !open}
    <p class="mt-1 text-xs text-muted-foreground" data-testid="database-home-update-first">
      {homeUpdateFirstText(component.version)}
    </p>
  {/if}
</div>
