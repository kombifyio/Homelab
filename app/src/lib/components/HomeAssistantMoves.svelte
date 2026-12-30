<!--
  Moves of Home Assistant to another system and back: which way it goes, what
  both systems were seen doing, the copy and until when the owner can answer.
  Opening this changes nothing. An answer is given once and by hand; whatever
  comes back, the state is read again and nothing is sent a second time.
-->
<script lang="ts">
  import { onMount, tick, untrack } from "svelte";
  import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
  import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
  import type { ExistingInstallations } from "#lib/adoption/existing-home-assistant.js";
  import {
    confirmMove,
    moveAnswerable,
    moveControl,
    moveExpired,
    moveRefusal,
    moveReturnable,
    movesOf,
    moveStep,
    questionOf,
    requestReturn,
    type HomeAssistantMove,
    type MoveDirection,
    type MoveSystem,
  } from "#lib/adoption/home-assistant-move.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";

  let {
    list,
    reading,
    refused = false,
    onRead,
  }: {
    /** What the page read last; null while nothing current is known. */
    list: ExistingInstallations | null;
    /** A newer state is being read, so nothing shown can be answered. */
    reading: boolean;
    refused?: boolean;
    /** Reads again; the page shows only its latest reading. */
    onRead: () => Promise<void>;
  } = $props();

  const uid = $props.id();
  const DIRECTION: Record<MoveDirection, MessageKey> = {
    cutover: "ui.homeAssistantMove.direction.cutover",
    return: "ui.homeAssistantMove.direction.return",
  };
  const PHASE: Record<HomeAssistantMove["phase"], MessageKey> = {
    preparing: "ui.homeAssistantMove.phase.preparing",
    awaiting_confirmation: "ui.homeAssistantMove.phase.awaiting",
    running: "ui.homeAssistantMove.phase.running",
    completed: "ui.homeAssistantMove.phase.completed",
    failed: "ui.homeAssistantMove.phase.failed",
    unknown: "ui.homeAssistantMove.phase.unknown",
  };
  const STATE: Record<MoveSystem["state"], MessageKey> = {
    running: "ui.homeAssistantMove.state.running",
    isolated: "ui.homeAssistantMove.state.isolated",
    stopped: "ui.homeAssistantMove.state.stopped",
    unknown: "ui.homeAssistantMove.state.unknown",
  };

  const current = $derived(movesOf(list));
  const moves = $derived(current.moves);
  /** A move was shown or could not be read, so losing the state is said. */
  let shown = $state(false);
  /** Whether a move exists could not be read; that is never "none". */
  const unread = $derived(current.unread || (list === null && shown));
  let notice = $state("");
  let unlockHref = $state("");
  /** Moves a refusal said this about, until one of their systems is seen running. */
  let maybeOff = $state<string[]>([]);
  let agreedTo = $state("");
  let busy = $state(false);
  const held = $derived(busy || reading);
  let now = $state(Date.now());
  let section = $state<HTMLElement>();

  const readable = (value?: string) =>
    value && !Number.isNaN(Date.parse(value)) ? value : "";
  const time = (value: string) =>
    formatDateTime(new Date(value), {
      dateStyle: "medium",
      timeStyle: "short",
    });
  const seen = (system: MoveSystem) => {
    const state = tr(STATE[system.state] ?? STATE.unknown);
    const at = readable(system.observed_at);
    return at
      ? tr("ui.homeAssistantMove.seen", { state, time: time(at) })
      : state;
  };

  let gone = false;

  async function send(move: HomeAssistantMove, kind: "confirm" | "return") {
    const shownList = list;
    try {
      await recheckPageAccount("decision");
    } catch (cause) {
      notice = tr(
        isSessionRenewalPending(cause)
          ? "ui.homeAssistantMove.notTaken"
          : "ui.homeAssistantMove.accountUnverified",
      );
      return;
    }
    if (gone) return;
    // The question may have changed or expired while the account was checked.
    if (reading || refused || list !== shownList) {
      notice = tr("ui.homeAssistantMove.changed");
      return;
    }
    if (kind === "confirm" && moveExpired(move, Date.now())) {
      notice = tr("ui.homeAssistantMove.expired");
      return;
    }
    try {
      if (kind === "confirm") {
        await confirmMove(move);
        notice = tr("ui.homeAssistantMove.sent");
      } else {
        await requestReturn(move);
        notice = tr("ui.homeAssistantMove.returnRequested");
      }
    } catch (cause) {
      const refusal = moveRefusal(cause);
      notice = refusal.text;
      unlockHref = refusal.unlockHref ?? "";
      if (refusal.bothMayBeOff && !maybeOff.includes(move.move_run_id))
        maybeOff = [...maybeOff, move.move_run_id];
    }
  }

  async function run(request?: {
    move: HomeAssistantMove;
    kind: "confirm" | "return";
  }) {
    if (held || refused) return;
    busy = true;
    notice = agreedTo = unlockHref = "";
    if (request) await send(request.move, request.kind);
    if (gone) return;
    await onRead();
    if (gone) return;
    busy = false;
    await tick();
    section?.querySelector<HTMLElement>("[data-notice]")?.focus();
  }

  function answer(move: HomeAssistantMove) {
    now = Date.now();
    if (
      agreedTo !== questionOf(move) ||
      !moveAnswerable(move) ||
      moveExpired(move, now)
    )
      return;
    void run({ move, kind: "confirm" });
  }

  // Every reading asks anew, also one that failed or looks the same.
  $effect(() => {
    const next = movesOf(list);
    untrack(() => {
      agreedTo = "";
      now = Date.now();
      shown ||= next.moves.length > 0 || next.unread;
      maybeOff = maybeOff.filter(
        (id) =>
          !next.moves.some(
            ({ move_run_id, original, target }) =>
              move_run_id === id &&
              [original.state, target.state].includes("running"),
          ),
      );
    });
  });
  onMount(() => {
    const clock = setInterval(() => (now = Date.now()), 1000);
    return () => {
      gone = true;
      clearInterval(clock);
    };
  });
</script>

{#snippet offWarning()}
  <p
    class="rounded-lg border border-destructive p-3 font-medium text-destructive"
    role="alert"
    data-testid="move-maybe-off"
  >
    {tr("ui.homeAssistantMove.maybeOff")}
  </p>
{/snippet}

{#if moves.length > 0 || unread || notice || maybeOff.length > 0}
  <section
    bind:this={section}
    class="mb-6 space-y-3 text-sm"
    aria-labelledby={`${uid}-title`}
    aria-busy={held}
    data-testid="home-assistant-moves"
  >
    <h2 id={`${uid}-title`} class="text-lg font-semibold">
      {tr("ui.homeAssistantMove.title")}
    </h2>
    {#if notice}<p
        role="status"
        tabindex="-1"
        data-notice
        data-testid="move-notice"
      >
        {notice}
        {#if unlockHref}<a
            class="block text-primary hover:underline"
            href={unlockHref}
            data-testid="move-unlock">{tr("ui.homeAssistantMove.openLocked")}</a
          >{/if}
      </p>{/if}
    {#if maybeOff.some((id) => !moves.some((move) => move.move_run_id === id))}
      {@render offWarning()}
    {/if}
    {#if unread}<p class="text-warning" role="status" data-testid="move-unread">
        {tr("ui.homeAssistantMove.unread")}
      </p>{/if}
    {#each moves as move (move.run_id)}
      {@const back = move.direction === "return"}
      {@const over = moveExpired(move, now)}
      {@const question = questionOf(move)}
      {@const step = moveStep(move)}
      {@const control = moveControl(move)}
      <article
        class="space-y-3 rounded-xl border border-border bg-card p-4"
        data-testid="home-assistant-move"
        data-direction={move.direction}
        data-phase={move.phase}
      >
        <div>
          <h3 class="font-medium">
            {tr(DIRECTION[move.direction] ?? "ui.homeAssistantMove.title")}
          </h3>
          <p class:text-warning={move.phase === "failed" || !PHASE[move.phase]}>
            {tr(PHASE[move.phase] ?? PHASE.unknown)}
          </p>
          {#if step}<p data-testid="move-step">
              {tr("ui.homeAssistantMove.step", { step: tr(step) })}
            </p>{/if}
          {#if control}<p class="text-warning" data-testid="move-control">
              {tr(control)}
            </p>{/if}
        </div>
        <dl
          class="grid gap-x-4 gap-y-2 sm:grid-cols-[max-content_1fr] [&_dt]:text-muted-foreground"
        >
          <dt>{tr("ui.homeAssistantMove.original")}</dt>
          <dd data-testid="move-original">{seen(move.original)}</dd>
          <dt>{tr("ui.homeAssistantMove.target")}</dt>
          <dd data-testid="move-target">{seen(move.target)}</dd>
          <dt>{tr("ui.homeAssistantMove.copy")}</dt>
          <dd data-testid="move-copy">
            {#if move.copy && readable(move.copy.made_at)}
              {tr(
                move.copy.of === "target"
                  ? "ui.homeAssistantMove.copy.target"
                  : "ui.homeAssistantMove.copy.original",
                { time: time(move.copy.made_at) },
              )}
              {#if move.copy.state !== "current"}<span
                  class="block text-warning"
                  >{tr(
                    move.copy.state === "outdated"
                      ? "ui.homeAssistantMove.copy.outdated"
                      : "ui.homeAssistantMove.copy.unknown",
                  )}</span
                >{/if}
            {:else if back && move.phase === "awaiting_confirmation"}{tr(
                "ui.homeAssistantMove.copy.after",
              )}{:else}{tr("ui.homeAssistantMove.copy.none")}{/if}
          </dd>
        </dl>
        {#if maybeOff.includes(move.move_run_id)}{@render offWarning()}{/if}
        {#if move.phase === "awaiting_confirmation"}
          {#if over || !move.confirmation}
            <p class="text-warning" data-testid="move-expired">
              {tr("ui.homeAssistantMove.expired")}
            </p>
          {:else if !moveAnswerable(move)}
            <p class="text-warning" data-testid="move-blocked">
              {tr("ui.homeAssistantMove.blocked")}
            </p>
          {:else}
            <p>
              {tr(
                back
                  ? "ui.homeAssistantMove.effect.return"
                  : "ui.homeAssistantMove.effect.cutover",
              )}
            </p>
            <p class="text-muted-foreground">
              {tr("ui.homeAssistantMove.until", {
                time: time(move.confirmation.expires_at),
              })}
            </p>
            <label class="flex items-start gap-2">
              <input
                type="checkbox"
                class="mt-1"
                disabled={held}
                bind:checked={
                  () => agreedTo === question,
                  (value) => (agreedTo = value ? question : "")
                }
                data-testid="move-agree"
              />
              {tr(
                back
                  ? "ui.homeAssistantMove.agree.return"
                  : "ui.homeAssistantMove.agree.cutover",
              )}
            </label>
            <Button
              variant="primary"
              disabled={held || agreedTo !== question}
              onclick={() => answer(move)}
              testId="move-confirm"
              >{tr(
                back
                  ? "ui.homeAssistantMove.confirm.return"
                  : "ui.homeAssistantMove.confirm.cutover",
              )}</Button
            >
          {/if}
        {/if}
        {#if moveReturnable(move)}
          <div class="space-y-2">
            <p class="text-muted-foreground">
              {tr("ui.homeAssistantMove.requestReturnNote")}
            </p>
            <Button
              variant="secondary"
              disabled={held}
              onclick={() => void run({ move, kind: "return" })}
              testId="move-request-return"
              >{tr("ui.homeAssistantMove.requestReturn")}</Button
            >
          </div>
        {/if}
        {#if readable(move.read_at)}<p class="text-xs text-muted-foreground">
            {tr("ui.homeAssistantMove.readAt", { time: time(move.read_at) })}
          </p>{/if}
      </article>
    {/each}
    {#if !refused}
      <Button
        variant="secondary"
        disabled={held}
        onclick={() => void run()}
        testId="move-read-again"
        >{tr("ui.existingHomeAssistant.checkAgain")}</Button
      >
    {/if}
  </section>
{/if}
