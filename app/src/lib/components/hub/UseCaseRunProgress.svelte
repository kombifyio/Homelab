<script lang="ts">
  import { onMount } from "svelte";
  import { getJob, type JobDetail } from "#lib/api/jobs.js";
  import { tr } from "#lib/i18n.svelte.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { emitCreationEvent } from "#lib/creation/host.js";
  import { getTroubleshootingForError } from "#lib/wizard/provider-errors.js";
  import { jobStepLabel } from "#lib/wizard/task-status.js";

  let {
    stackId,
    jobIds,
    runId = "",
    onsettled,
  }: {
    stackId: string;
    jobIds: string[];
    runId?: string;
    /** Every job reached its end; `succeeded` when all of them completed. */
    onsettled?: (succeeded: boolean) => void;
  } = $props();
  const ids = $derived([...new Set(jobIds.filter(Boolean))]);
  let jobs = $state<Record<string, JobDetail>>({});
  let unavailable = $state(false);
  const succeeded = (job: JobDetail | undefined) =>
    job?.state === "completed" || job?.state === "success";
  const failed = (job: JobDetail | undefined) =>
    ["failed", "error", "canceled", "cancelled"].includes(job?.state ?? "");
  const finished = $derived(
    ids.length > 0 &&
      ids.every((id) => succeeded(jobs[id]) || failed(jobs[id])),
  );
  const complete = $derived(
    ids.length > 0 && ids.every((id) => succeeded(jobs[id])),
  );
  const needsAttention = $derived(ids.some((id) => failed(jobs[id])));

  // The change waits for the server's own work, or did not start because that
  // took too long (Core steps StepServerBusy and StepServerStayedBusy). A job
  // that was cut off while it waited shows its own reason.
  const busyText = (job: JobDetail | undefined) =>
    job?.step === "server_stayed_busy" && job.state === "failed"
      ? "useCaseRun.serverStayedBusy"
      : job?.step === "server_busy" && !failed(job)
        ? "useCaseRun.serverBusy"
        : undefined;

  // The host hears the same state this view shows, once per change.
  const phase = $derived(
    ids.map((id) => jobs[id]?.step || jobs[id]?.state).find(Boolean) ?? "",
  );
  $effect(() => {
    if (finished) {
      onsettled?.(complete);
      emitCreationEvent({
        event: "completed",
        runId,
        stackId,
        outcome: complete ? "succeeded" : "failed",
      });
    } else if (phase) {
      emitCreationEvent({ event: "progress", runId, phase });
    }
  });

  onMount(() => {
    let disposed = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    async function refresh() {
      const current = await Promise.allSettled(ids.map((id) => getJob(id)));
      if (disposed) return;
      let missing = false;
      for (const [index, id] of ids.entries()) {
        const result = current[index];
        if (
          result?.status !== "fulfilled" ||
          result.value.kit_deployment_id !== stackId
        ) {
          missing = true;
          continue;
        }
        jobs[id] = result.value;
      }
      unavailable = missing;
      if (!finished || missing) timer = setTimeout(refresh, 5_000);
    }
    void refresh();
    return () => {
      disposed = true;
      if (timer) clearTimeout(timer);
    };
  });
</script>

<div
  class="mt-4 space-y-3"
  data-testid="use-case-run-progress"
  data-complete={complete}
  data-failed={needsAttention}
>
  <p role="status" class="text-sm text-foreground">
    {tr(
      complete
        ? "useCaseRun.complete"
        : needsAttention
          ? "useCaseRun.failed"
          : "useCaseRun.running",
    )}
  </p>
  {#if unavailable || ids.length === 0}
    <ErrorCallout
      message={tr("useCaseRun.unavailable")}
      testId="use-case-run-unavailable"
    />
  {/if}
  <ul class="space-y-2">
    {#each ids as id (id)}
      {@const job = jobs[id]}
      {@const busy = busyText(job)}
      {@const step = succeeded(job) ? undefined : jobStepLabel(job?.step)}
      <li
        class="text-sm"
        data-testid="use-case-run-job"
        data-job-id={id}
        data-state={job?.state ?? "unknown"}
      >
        <span class="font-medium"
          >{tr(
            succeeded(job)
              ? "useCaseRun.done"
              : failed(job)
                ? "useCaseRun.attention"
                : "useCaseRun.pending",
          )}</span
        >
        {#if busy}<span class="text-muted-foreground">
            — {tr(busy)}</span
          >{:else if step}<span class="text-muted-foreground">
            — {step}</span
          >{/if}
        {#if failed(job) && job?.error && !busy}
          <!-- The server's own text is English and technical. -->
          {@const help = getTroubleshootingForError(job.error)}
          <ErrorCallout
            class="mt-2"
            title={help.message}
            message={help.details}
            details={job.error}
          />
        {/if}
      </li>
    {/each}
  </ul>
</div>
