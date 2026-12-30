<script lang="ts">
  import { tr, formatDateTime, type MessageKey } from "#lib/i18n.svelte.js";
  import { untrack } from "svelte";
  import { TriangleAlert } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    denialReason,
    isRollbackRecordGap,
    listGuardOutcomes,
    resolveGuardOutcome,
    type GuardOutcomeDisposition,
    type GuardOutcomeResolution,
    type GuardUnresolvedOutcome,
  } from "#lib/api/guard.js";
  import GuardStepUpNotice from "./GuardStepUpNotice.svelte";

  interface Props {
    workerId: string;
    /** Count the heartbeat reported; triggers a reload when the heartbeat changes. */
    reportedUnresolved?: number;
    /** Called after a resolution committed so the page can reread the facts. */
    onResolved?: () => void | Promise<void>;
  }

  let { workerId, reportedUnresolved = 0, onResolved }: Props = $props();

  const DISPOSITIONS: GuardOutcomeDisposition[] = [
    "verified_applied",
    "verified_not_applied",
    "accept_unknown",
  ];
  const VERIFIED_DISPOSITIONS: GuardOutcomeDisposition[] = [
    "verified_applied",
    "verified_not_applied",
  ];
  const NOTE_MAX = 400;
  const encoder = new TextEncoder();

  interface OutcomeReceipt {
    key: string;
    resolution: GuardOutcomeResolution;
    rollback: boolean;
    rollbackRunId?: string;
  }

  let outcomes = $state<GuardUnresolvedOutcome[]>([]);
  let loading = $state(false);
  let loadFailed = $state(false);
  let active = $state.raw<GuardUnresolvedOutcome | null>(null);
  let disposition = $state<GuardOutcomeDisposition | undefined>();
  let note = $state("");
  let confirming = $state(false);
  let submitting = $state(false);
  let error = $state<string | null>(null);
  let stale = $state(false);
  let stepUpRequired = $state(false);
  let receipt = $state<OutcomeReceipt | null>(null);
  let scope = 0;
  let latestRead = 0;
  let activeAttempt = 0;

  // Injective HTML/CSS-safe token so different rollback runs or an ordinary
  // outcome sharing the same command_id never collide on keys, DOM IDs or names.
  function encodeKeyPart(value: string): string {
    return Array.from(encoder.encode(value), (byte) => {
      if (
        (byte >= 0x30 && byte <= 0x39) ||
        (byte >= 0x41 && byte <= 0x5a) ||
        (byte >= 0x61 && byte <= 0x7a)
      ) {
        return String.fromCharCode(byte);
      }
      return `_${byte.toString(16).padStart(2, "0")}`;
    }).join("");
  }

  function outcomeKey(
    outcome: Pick<
      GuardUnresolvedOutcome,
      "command_id" | "rollback_run_id" | "reason"
    >,
  ): string {
    const kind = isRollbackRecordGap(outcome) ? "rollback" : "outcome";
    return `${kind}-${encodeKeyPart(outcome.rollback_run_id ?? "")}-${encodeKeyPart(outcome.command_id)}`;
  }

  // A list refresh cannot give a note or confirmation to a different attempt.
  function sameAttempt(a: GuardUnresolvedOutcome, b: GuardUnresolvedOutcome) {
    return (
      outcomeKey(a) === outcomeKey(b) &&
      a.revision === b.revision &&
      (a.reason ?? "") === (b.reason ?? "") &&
      a.operation === b.operation
    );
  }

  async function load() {
    const id = workerId;
    if (!id) return;
    const read = ++latestRead;
    loading = true;
    try {
      const current = await listGuardOutcomes(id);
      if (read !== latestRead || id !== workerId) return;
      if (active && !current.some((item) => sameAttempt(item, active!))) {
        close();
        stale = true;
      }
      outcomes = current;
      loadFailed = false;
    } catch {
      if (read === latestRead && id === workerId) loadFailed = true;
    } finally {
      if (read === latestRead && id === workerId) loading = false;
    }
  }

  // A changed heartbeat count means the list may have changed too.
  let lastReported: number | undefined;
  $effect(() => {
    const id = workerId;
    untrack(() => {
      scope++;
      latestRead++;
      lastReported = reportedUnresolved;
      close();
      outcomes = [];
      loading = loadFailed = stale = submitting = false;
      receipt = null;
      if (id) void load();
    });
    return () => {
      scope++;
      latestRead++;
      activeAttempt++;
    };
  });

  $effect(() => {
    const next = reportedUnresolved;
    const changed = lastReported !== undefined && next !== lastReported;
    lastReported = next;
    if (changed)
      untrack(() => {
        if (workerId) void load();
      });
  });

  function open(outcome: GuardUnresolvedOutcome) {
    close();
    active = { ...outcome };
    if (!isRollbackRecordGap(outcome)) disposition = "verified_not_applied";
    stale = false;
    receipt = null;
  }

  function close() {
    activeAttempt++;
    active = null;
    disposition = undefined;
    note = "";
    confirming = false;
    error = null;
    stepUpRequired = false;
  }

  const activeKey = $derived(active ? outcomeKey(active) : null);
  const verifying = $derived(isRollbackRecordGap(active));
  const availableDispositions = $derived(
    verifying ? VERIFIED_DISPOSITIONS : DISPOSITIONS,
  );
  const bytes = $derived(encoder.encode(note.trim()).byteLength);
  const ready = $derived(
    !!disposition &&
      availableDispositions.includes(disposition) &&
      bytes > 0 &&
      bytes <= NOTE_MAX &&
      (verifying || active?.rollback_run_id === undefined),
  );

  async function submit() {
    if (!active || !disposition || !ready || !confirming || submitting) return;
    const target = active;
    const targetKey = outcomeKey(target);
    const isRollback = isRollbackRecordGap(target);
    const id = workerId;
    const session = scope;
    const attempt = activeAttempt;
    submitting = true;
    error = null;
    stepUpRequired = false;
    try {
      const result = await resolveGuardOutcome(id, target, {
        disposition,
        expected_revision: target.revision,
        note: note.trim(),
      });
      if (session !== scope || workerId !== id) return;
      receipt = {
        key: targetKey,
        resolution: result,
        rollback: isRollback,
        rollbackRunId: target.rollback_run_id,
      };
      stale = false;
      close();
      outcomes = outcomes.filter((item) => !sameAttempt(item, target));
      await load();
    } catch (cause) {
      if (
        session !== scope ||
        workerId !== id ||
        attempt !== activeAttempt ||
        !active ||
        !sameAttempt(active, target)
      )
        return;
      const parsed = parseApiError(cause);
      const reason = denialReason(parsed.details);
      confirming = false;
      if (
        parsed.isForbidden &&
        reason === "outcome_resolution_step_up_required"
      ) {
        stepUpRequired = true;
      } else if (
        parsed.isNotFound ||
        reason === "outcome_revision_stale" ||
        reason === "outcome_not_unresolved"
      ) {
        close();
        stale = true;
        await load();
      } else {
        error = parsed.message;
      }
      return;
    } finally {
      if (session === scope) submitting = false;
    }
    if (session === scope && workerId === id) await onResolved?.();
  }

  const FORWARD_DISPOSITION_KEYS: Record<
    GuardOutcomeDisposition,
    { label: MessageKey; hint: MessageKey }
  > = {
    verified_applied: {
      label: "guard.outcomes.disposition.verified_applied",
      hint: "guard.outcomes.disposition.verified_applied.hint",
    },
    verified_not_applied: {
      label: "guard.outcomes.disposition.verified_not_applied",
      hint: "guard.outcomes.disposition.verified_not_applied.hint",
    },
    accept_unknown: {
      label: "guard.outcomes.disposition.accept_unknown",
      hint: "guard.outcomes.disposition.accept_unknown.hint",
    },
  };

  const ROLLBACK_DISPOSITION_KEYS: Partial<
    Record<GuardOutcomeDisposition, { label: MessageKey; hint: MessageKey }>
  > = {
    verified_applied: {
      label: "guard.outcomes.rollback.disposition.verified_applied",
      hint: "guard.outcomes.rollback.disposition.verified_applied.hint",
    },
    verified_not_applied: {
      label: "guard.outcomes.rollback.disposition.verified_not_applied",
      hint: "guard.outcomes.rollback.disposition.verified_not_applied.hint",
    },
  };

  function dispositionEntry(value: string, rollback: boolean) {
    const map = rollback ? ROLLBACK_DISPOSITION_KEYS : FORWARD_DISPOSITION_KEYS;
    return Object.hasOwn(map, value)
      ? map[value as GuardOutcomeDisposition]
      : undefined;
  }

  function dispositionLabel(value: string, rollback: boolean): string {
    const entry = dispositionEntry(value, rollback);
    return entry ? tr(entry.label) : value;
  }

  function dispositionHint(
    value: GuardOutcomeDisposition,
    rollback: boolean,
  ): string {
    const entry = dispositionEntry(value, rollback);
    return entry ? tr(entry.hint) : "";
  }

  function since(iso: string): string {
    return formatDateTime(iso, { dateStyle: "medium", timeStyle: "short" });
  }
</script>

{#if outcomes.length > 0 || receipt || stale || loadFailed}
  <section
    class="rounded-lg border border-border bg-muted/20 p-4"
    aria-labelledby="guard-outcomes-title"
    data-testid="guard-outcomes"
  >
    <h3 id="guard-outcomes-title" class="text-sm font-semibold text-foreground">
      {tr("guard.outcomes.title")}
    </h3>
    <p class="mt-1 text-xs text-muted-foreground">
      {tr("guard.outcomes.intro")}
    </p>

    {#if stale}
      <p class="mt-3 text-xs text-warning" role="alert">
        {tr("guard.outcomes.stale")}
      </p>
    {/if}

    {#if receipt}
      <p
        class="mt-3 rounded-md border border-success/40 bg-success/10 p-3 text-xs text-foreground [overflow-wrap:anywhere]"
        role="status"
        data-testid="guard-outcome-receipt"
        data-command-id={receipt.resolution.command_id}
        data-rollback-run-id={receipt.rollbackRunId || undefined}
        data-outcome-key={receipt.key}
      >
        {tr("guard.outcomes.receipt", {
          command: receipt.rollbackRunId
            ? `${receipt.resolution.command_id} · ${receipt.rollbackRunId}`
            : receipt.resolution.command_id,
          revision: receipt.resolution.revision,
          disposition: dispositionLabel(
            receipt.resolution.disposition,
            receipt.rollback,
          ),
          actor: receipt.resolution.actor,
        })}
        {receipt.resolution.fence_released
          ? tr("guard.outcomes.fenceReleased")
          : ""}
      </p>
    {/if}

    {#if loadFailed}
      <div
        class="mt-3 flex flex-wrap items-center justify-between gap-2 rounded-md border border-warning/40 bg-warning/10 p-3 text-xs text-foreground"
        role="alert"
        data-testid="guard-outcomes-load-error"
      >
        <p class="text-warning">{tr("guard.outcomes.loadFailed")}</p>
        <Button
          variant="secondary"
          size="sm"
          testId="guard-outcomes-retry"
          disabled={loading || submitting || !workerId}
          onclick={() => void load()}
        >
          {loading ? tr("errorCallout.retrying") : tr("common.retry")}
        </Button>
      </div>
    {/if}

    {#if outcomes.length > 0}
      <ul class="mt-3 flex flex-col gap-3">
        {#each outcomes as outcome (outcomeKey(outcome))}
          {@const key = outcomeKey(outcome)}
          {@const gap = isRollbackRecordGap(outcome)}
          {@const isActive = activeKey === key}
          <li
            class="rounded-md border border-border bg-background p-3"
            data-testid="guard-outcome"
            data-command-id={outcome.command_id}
            data-rollback-run-id={outcome.rollback_run_id || undefined}
            data-outcome-key={key}
          >
            <div class="flex flex-wrap items-start justify-between gap-2">
              <div class="min-w-0">
                <p class="text-sm font-medium text-foreground">
                  {gap
                    ? tr("guard.outcomes.rollback.title")
                    : outcome.operation}
                </p>
                <p
                  class="mt-0.5 font-mono text-[11px] text-muted-foreground [overflow-wrap:anywhere]"
                >
                  {outcome.command_id}{#if outcome.rollback_run_id}
                    · {outcome.rollback_run_id}{/if}
                </p>
                <p class="mt-1 flex items-center gap-1.5 text-xs text-warning">
                  <TriangleAlert
                    class="h-3.5 w-3.5 shrink-0"
                    aria-hidden="true"
                  />
                  {outcome.state === "needs_operator"
                    ? tr("guard.outcomes.needsOperator")
                    : tr("guard.outcomes.reconciling")}
                  <span class="text-muted-foreground"
                    >· {tr("guard.outcomes.since", {
                      at: since(outcome.unresolved_since),
                    })}</span
                  >
                </p>
                {#if outcome.reason}
                  <p class="mt-1 text-xs text-muted-foreground">
                    {gap
                      ? tr("guard.outcomes.rollback.missing")
                      : tr("guard.detail.reasonCode", { code: outcome.reason })}
                  </p>
                {/if}
              </div>
              {#if !isActive}
                <Button
                  variant="secondary"
                  size="sm"
                  testId="guard-outcome-resolve"
                  disabled={submitting}
                  onclick={() => open(outcome)}
                >
                  {tr("guard.outcomes.resolve")}
                </Button>
              {/if}
            </div>

            {#if isActive}
              <div class="mt-3 flex flex-col gap-3 border-t border-border pt-3">
                <fieldset
                  class="flex flex-col gap-2"
                  aria-labelledby="guard-disposition-legend-{key}"
                >
                  <legend
                    id="guard-disposition-legend-{key}"
                    class="text-xs font-medium text-foreground"
                  >
                    {tr(
                      gap
                        ? "guard.outcomes.rollback.dispositionLabel"
                        : "guard.outcomes.dispositionLabel",
                    )}
                  </legend>
                  {#each availableDispositions as option (option)}
                    {@const optionId = `guard-disposition-${key}-${option}`}
                    {@const hintId = `guard-disposition-hint-${key}-${option}`}
                    <label
                      for={optionId}
                      class="flex items-start gap-2 text-xs text-foreground"
                    >
                      <input
                        id={optionId}
                        type="radio"
                        name="guard-disposition-{key}"
                        value={option}
                        aria-describedby={hintId}
                        bind:group={disposition}
                        disabled={submitting || confirming}
                        class="mt-0.5"
                      />
                      <span>
                        <span class="font-medium"
                          >{dispositionLabel(option, gap)}</span
                        >
                        <span id={hintId} class="block text-muted-foreground"
                          >{dispositionHint(option, gap)}</span
                        >
                      </span>
                    </label>
                  {/each}
                </fieldset>

                <div>
                  <label
                    class="text-xs font-medium text-foreground"
                    for="guard-note-{key}"
                    >{tr("guard.outcomes.noteLabel")}</label
                  >
                  <textarea
                    id="guard-note-{key}"
                    name="guard-note-{key}"
                    class="mt-1 w-full rounded-md border border-border bg-background px-3 py-2 text-sm"
                    rows="3"
                    maxlength={NOTE_MAX}
                    aria-invalid={bytes > NOTE_MAX}
                    aria-describedby="guard-note-hint-{key}"
                    bind:value={note}
                    disabled={submitting || confirming}
                    data-testid="guard-outcome-note"></textarea>
                  <p
                    id="guard-note-hint-{key}"
                    class="mt-0.5 text-[11px]"
                    class:text-destructive={bytes > NOTE_MAX}
                    class:text-muted-foreground={bytes <= NOTE_MAX}
                  >
                    {tr("guard.outcomes.noteHint", {
                      used: bytes,
                      max: NOTE_MAX,
                    })}
                  </p>
                </div>

                {#if confirming}
                  <div
                    class="rounded-md border border-warning/50 bg-warning/10 p-3 text-xs text-foreground"
                    role="alertdialog"
                    aria-labelledby="guard-confirm-title-{key}"
                    aria-describedby="guard-confirm-body-{key}"
                  >
                    <p id="guard-confirm-title-{key}" class="font-medium">
                      {tr(
                        gap
                          ? "guard.outcomes.rollback.confirmTitle"
                          : "guard.outcomes.confirmTitle",
                      )}
                    </p>
                    <p id="guard-confirm-body-{key}" class="mt-1">
                      {tr(
                        gap
                          ? "guard.outcomes.rollback.confirmBody"
                          : "guard.outcomes.confirmBody",
                      )}
                    </p>
                  </div>
                {/if}

                {#if stepUpRequired}
                  <GuardStepUpNotice
                    testId="guard-outcome-stepup"
                    body={tr("guard.outcomes.stepUp")}
                    onConfirmed={() => (stepUpRequired = false)}
                  />
                {/if}

                {#if error}
                  <p
                    class="text-xs text-destructive"
                    role="alert"
                    data-testid="guard-outcome-error"
                  >
                    {error}
                  </p>
                {/if}

                <div class="flex flex-wrap gap-2">
                  {#if confirming}
                    <Button
                      variant={gap ? "primary" : "destructive"}
                      size="sm"
                      testId="guard-outcome-confirm"
                      disabled={submitting || !ready}
                      onclick={() => void submit()}
                    >
                      {submitting
                        ? tr(
                            gap
                              ? "guard.outcomes.rollback.releasing"
                              : "guard.outcomes.releasing",
                          )
                        : tr(
                            gap
                              ? "guard.outcomes.rollback.confirm"
                              : "guard.outcomes.confirm",
                          )}
                    </Button>
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={submitting}
                      onclick={() => (confirming = false)}
                    >
                      {tr("guard.outcomes.back")}
                    </Button>
                  {:else}
                    <Button
                      variant="primary"
                      size="sm"
                      testId="guard-outcome-continue"
                      disabled={!ready || submitting}
                      onclick={() => {
                        error = null;
                        stepUpRequired = false;
                        confirming = true;
                      }}
                    >
                      {tr("guard.outcomes.review")}
                    </Button>
                    <Button variant="ghost" size="sm" onclick={close}>
                      {tr("guard.outcomes.cancel")}
                    </Button>
                  {/if}
                </div>
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </section>
{/if}
