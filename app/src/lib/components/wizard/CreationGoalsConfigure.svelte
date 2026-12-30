<script lang="ts">
  import { onDestroy, onMount, tick, untrack, type Snippet } from "svelte";
  import {
    ChevronDown,
    ChevronLeft,
    ChevronRight,
    CircleCheck,
    Plus,
    X,
  } from "@lucide/svelte";
  import {
    UseCaseCardCompact,
    useCaseLabels,
    type SetupHardwareHints,
  } from "@kombiverselabs/ui/usecase";
  import type {
    CreationGoal,
    CreationStackChoices,
  } from "#lib/wizard/creationGoals.js";
  import { goalSummary, goalTitle } from "#lib/wizard/creationGoalText.js";
  import type { GoalConfigKey } from "#lib/wizard/index.js";
  import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { GoalsSlice } from "#lib/creation/core/index.js";
  import { revealWizardFields } from "#lib/wizard/validation-context.js";
  import CreationGoalCard from "./CreationGoalCard.svelte";
  import { goalDecision } from "./creation-goal-card/setup-result.js";
  import InfoTip from "./InfoTip.svelte";
  import CapacityHint from "./CapacityHint.svelte";
  import { localUseCaseArt } from "./use-case-art.js";
  import type {
    CapacityHint as CapacityHintModel,
    CapacitySize,
  } from "#lib/wizard/capacity-view.js";
  import type {
    DetectedExistingApp,
    SmartHomeRecommendation,
  } from "#lib/api/unifier.js";

  /**
   * Browse freely, accept the proposed package or open the full setup.
   * Confirmations help navigate this stage. They never gate the wizard.
   */
  let {
    cards,
    planned = [],
    config = $bindable(),
    runtimeCatalog,
    reviewMode = false,
    onGoalChange,
    onSettingChange,
    hardware = {},
    single,
    initial,
    onadd,
    ondisclose,
    capacityHint,
    onCapacitySize,
    onCapacityOmit,
    smartHomeRecommendation,
    detectedExistingApps = [],
    onAdoptExistingApp,
    onOverrideExistingApp,
    stackChoices,
    homelab,
  }: {
    /** The chosen use cases, in portfolio order. */
    cards: CreationGoal[];
    /** Upcoming use cases saved as interests have nothing to configure. */
    planned?: CreationGoal[];
    config: GoalsSlice;
    runtimeCatalog: Map<string, UseCaseCatalogView>;
    reviewMode?: boolean;
    onGoalChange: (goal: GoalConfigKey, value: boolean) => void;
    onSettingChange: (
      goal: GoalConfigKey,
      setting: string,
      value: string | boolean,
    ) => void;
    hardware?: SetupHardwareHints;
    /** The one use case the person came for: its card alone, without a list. */
    single?: CreationGoal;
    /** The use case to open first (a link that handed over its answers). */
    initial?: string;
    /** Back to the choice, to add a use case. */
    onadd: () => void;
    ondisclose?: (event: { kind: "drawer"; id: string; open: boolean }) => void;
    capacityHint?: CapacityHintModel;
    onCapacitySize?: (size: CapacitySize) => void;
    onCapacityOmit?: (goal: string) => void;
    smartHomeRecommendation?: SmartHomeRecommendation;
    detectedExistingApps?: DetectedExistingApp[];
    onAdoptExistingApp?: (app: DetectedExistingApp) => void;
    onOverrideExistingApp?: (app: DetectedExistingApp) => void;
    /** The homelab-wide answers each card starts from. */
    stackChoices: CreationStackChoices;
    /**
     * The homelab-wide questions (setup depth, where it is managed): beside
     * the list, or under the card of a single use case.
     */
    homelab?: Snippet;
  } = $props();

  const appearance = useCreationContext().appearance;
  const shown = $derived(single ? [single] : cards);
  function canFinish(card: CreationGoal) {
    const view = reviewMode ? card.catalog : runtimeCatalog.get(card.id);
    return (
      !!card.question &&
      !!config.goals?.[card.question.configKey] &&
      !!view &&
      !goalDecision(card, view, config, stackChoices).needsDecision
    );
  }
  const confirmed = $derived(
    shown.filter((card) =>
      stackChoices.progress.matches(config, card.id, card.catalog?.releaseTag),
    ),
  );
  const completed = $derived(confirmed.filter(canFinish));
  // A later refusal revokes confirmation. Checking another selection
  // must not bring the check back while the server is answering again.
  $effect(() => {
    for (const card of confirmed) {
      if (!completed.includes(card)) stackChoices.progress.forget(card.id);
    }
  });
  const allDone = $derived(
    shown.length > 0 && completed.length === shown.length,
  );
  let currentId = $state(
    untrack(
      () =>
        stackChoices.editingGoal ??
        (completed.some((card) => card.id === initial) ? undefined : initial) ??
        shown.find((card) => !completed.includes(card))?.id ??
        shown[0]?.id,
    ),
  );
  let editing = $state(untrack(() => stackChoices.editingGoal));
  let announcement = $state("");
  let advancing = false;
  // A conflict can live in another card, including a collapsed list.
  function revealCard(id: string) {
    if (shown.some((card) => card.id === id)) {
      currentId = id;
      editing = id;
      listOpen = false;
    }
  }
  revealWizardFields(["files-office", "files-app", "files-saved"], () =>
    revealCard("files"),
  );
  revealWizardFields(["photos-extras"], () => revealCard("photos"));
  revealWizardFields(["ai-chat", "ai-documents"], () => revealCard("ai"));
  revealWizardFields(["dev-app", "dev-runner", "dev-ai", "dev-saved"], () =>
    revealCard("dev"),
  );
  revealWizardFields(
    ["smart-home-origin", "smart-home-matter", "smart-home-openhab"],
    () => revealCard("smart-home"),
  );
  revealWizardFields(["mail-role", "mail-saved"], () => revealCard("mail"));
  // A removed use case leaves the list; the stage keeps its place.
  let lastIndex = 0;
  const index = $derived.by(() => {
    const found = shown.findIndex((card) => card.id === currentId);
    return found >= 0 ? found : Math.min(lastIndex, shown.length - 1);
  });
  const current = $derived(shown[index]);
  let stage = $state<HTMLElement>();
  onMount(() => {
    const editing = stackChoices?.editingGoal;
    if (!editing) return;
    // After step navigation moves focus to the page, narrow it to the
    // requested card. The next Tab reaches controls in this card.
    void tick().then(() => {
      if (current?.id !== editing) return;
      stage?.focus({ preventScroll: true });
      stage?.scrollIntoView({ block: "nearest" });
    });
  });
  let width = $state(0);
  // Switching the list layout also changes the measured element's height.
  // Wait for the next frame before changing it inside a resize notification.
  let resizeFrame: number | undefined;
  function measureWidth(next: number) {
    if (resizeFrame !== undefined) cancelAnimationFrame(resizeFrame);
    if (next === width) return;
    resizeFrame = requestAnimationFrame(() => {
      width = next;
      resizeFrame = undefined;
    });
  }
  onDestroy(() => {
    if (resizeFrame !== undefined) cancelAnimationFrame(resizeFrame);
  });
  // A hosted step can be narrow even on a large monitor.
  const compact = $derived(width < 700);
  const longList = $derived(!single && !compact && shown.length > 6);
  let listOpen = $state(false);
  let listToggle = $state<HTMLButtonElement>();
  const listId = $props.id();
  const heading = $derived(
    single
      ? tr("wizard.focus.title", { useCase: goalTitle(single) })
      : tr("wizard.goals.configure.title"),
  );

  $effect(() => {
    lastIndex = index;
  });
  // Only an intentional disclosure counts as opening technical setup.
  $effect(() => {
    const id = editing === current?.id ? editing : undefined;
    if (!id) return;
    untrack(() => ondisclose?.({ kind: "drawer", id, open: true }));
    return () =>
      untrack(() => ondisclose?.({ kind: "drawer", id, open: false }));
  });

  async function customize() {
    editing = current?.id;
    await tick();
    stage?.focus({ preventScroll: true });
    // Keep the wizard navigation in place when the artwork is in view.
    // The full guide may extend below the fold on a phone.
    stage?.querySelector(".goal-toolbar")?.scrollIntoView({ block: "nearest" });
  }

  async function finish(card: CreationGoal) {
    if (advancing || current?.id !== card.id) return;
    advancing = true;
    try {
      // Selecting a focused goal can bring back saved settings. Wait until
      // the frame has reconciled those before confirming the actual draft.
      await tick();
      if (current?.id !== card.id) return;
      if (!canFinish(current)) {
        stage
          ?.querySelector<HTMLElement>(
            '[role="alert"][tabindex="-1"], fieldset[aria-describedby] button:enabled',
          )
          ?.focus();
        return;
      }
      if (!completed.includes(current)) {
        stackChoices.progress.confirm(
          config,
          card.id,
          card.catalog?.releaseTag,
        );
        announcement = tr("wizard.goals.configure.completed", {
          useCase: goalTitle(card),
        });
      }
      const next = [...shown.slice(index + 1), ...shown.slice(0, index)].find(
        (item) => !completed.includes(item),
      );
      await show(next ? shown.indexOf(next) : index, "apply");
    } finally {
      advancing = false;
    }
  }

  async function show(
    target: number,
    source: "arrow" | "list" | "apply" = "arrow",
  ) {
    const card = shown[target];
    if (!card) return;
    if (source !== "apply") announcement = "";
    editing = undefined;
    currentId = card.id;
    if (compact && listOpen) {
      listOpen = false;
      if (source === "list") listToggle?.focus({ preventScroll: true });
    }
    await tick();
    // Applying a setup removes its button. Send keyboard focus to the new
    // card so the next Tab starts there, including in an embedded wizard.
    if (source === "apply") stage?.focus({ preventScroll: true });
    stage?.scrollIntoView({ block: "nearest" });
  }
</script>

<header class="goals-heading" class:single={Boolean(single)}>
  <div class="title">
    <h2>
      {width && width < 470 && !single && shown.length > 1
        ? tr("wizard.goals.configure.tab")
        : heading}
    </h2>
    <InfoTip
      topic={tr("wizard.goals.configure.tab")}
      text={tr(
        single ? "wizard.focus.subtitle" : "wizard.goals.configure.subtitle",
      )}
    />
  </div>
  {#if !single && shown.length > 1}
    <div class="carousel">
      <button
        type="button"
        class="arrow"
        data-testid="configure-previous"
        aria-label={tr("wizard.goals.configure.previous")}
        title={tr("wizard.goals.configure.previous")}
        disabled={index <= 0}
        onclick={() => show(index - 1)}
        ><ChevronLeft size={20} aria-hidden="true" /></button
      >
      <p class="position" aria-live="polite">
        {#if current}<span class="sr-only">{goalTitle(current)} · </span>{/if}
        {tr("wizard.goals.configure.position", {
          current: index + 1,
          total: shown.length,
        })}
      </p>
      <button
        type="button"
        class="arrow"
        data-testid="configure-next"
        aria-label={tr("wizard.goals.configure.next")}
        title={tr("wizard.goals.configure.next")}
        disabled={index >= shown.length - 1}
        onclick={() => show(index + 1)}
        ><ChevronRight size={20} aria-hidden="true" /></button
      >
    </div>
  {/if}
</header>

<span class="sr-only" role="status" aria-atomic="true">{announcement}</span>
<div
  class="configure"
  bind:clientWidth={null, measureWidth}
  class:compact
  class:longList
  class:single={Boolean(single)}
  data-testid="creation-goals-configure"
>
  {#if !single}
    <aside class="chosen" aria-label={tr("wizard.goals.configure.list")}>
      {#snippet addUseCase()}
        <button
          type="button"
          class="add"
          data-testid="configure-add"
          aria-label={tr("wizard.goals.configure.add")}
          title={tr("wizard.goals.configure.add")}
          onclick={onadd}
        >
          <Plus size={16} aria-hidden="true" />
          {#if !longList}<span>{tr("wizard.goals.configure.add")}</span>{/if}
        </button>
      {/snippet}
      {#snippet listLabel()}
        {tr("wizard.goals.configure.list")}
        <bdi dir="ltr" class:done={allDone} aria-hidden="true"
          >{completed.length} / {shown.length}</bdi
        >
        <span class="sr-only"
          >{tr("wizard.goals.configure.progress", {
            count: completed.length,
            total: shown.length,
          })}</span
        >
      {/snippet}
      {#if compact}
        <button
          type="button"
          class="chosen-title"
          aria-expanded={listOpen}
          aria-controls={listId}
          bind:this={listToggle}
          onclick={() => (listOpen = !listOpen)}
        >
          {@render listLabel()}
          <ChevronDown size={16} aria-hidden="true" />
        </button>
      {:else}
        <div class="chosen-title">
          {@render listLabel()}
          {#if longList}{@render addUseCase()}{/if}
        </div>
      {/if}
      <ul
        id={listId}
        hidden={compact && !listOpen}
        class:dense={shown.length > 3 || (!compact && width < 960)}
        class:many={shown.length > 6}
      >
        {#each shown as card, position (card.id)}
          {@const localArt = localUseCaseArt(card.id, $appearance === "dark")}
          {@const done = completed.includes(card)}
          {@const title = goalTitle(card)}
          <li
            class:current={position === index}
            data-testid={`configure-item-${card.id}`}
            data-local-art={localArt ? "true" : undefined}
            style:--local-art={localArt}
          >
            <UseCaseCardCompact
              name={title}
              description={goalSummary(card)}
              layout="row"
              labels={useCaseLabels(getLocale())}
              art={card.id}
              dark={$appearance === "dark"}
              planState="included"
              selected={position === index}
              selectable={false}
            />
            <button
              type="button"
              class="row-open"
              aria-current={position === index ? "true" : undefined}
              aria-label={tr("wizard.goals.configure.open", { useCase: title })}
              aria-describedby={done ? `${listId}-done-${card.id}` : undefined}
              onclick={() => show(position, "list")}
            >
              {#if done}
                <span
                  class="done"
                  data-testid={`configure-complete-${card.id}`}
                >
                  <CircleCheck size={20} strokeWidth={2.5} aria-hidden="true" />
                  <span class="sr-only" id={`${listId}-done-${card.id}`}>
                    {tr("wizard.goals.configure.completed", { useCase: title })}
                  </span>
                </span>
              {/if}
            </button>
            <button
              type="button"
              class="remove"
              data-testid={`configure-remove-${card.id}`}
              aria-label={`${tr("wizard.goals.remove")} · ${title}`}
              title={tr("wizard.goals.remove")}
              onclick={() => {
                if (card.question) onGoalChange(card.question.configKey, false);
              }}><X size={15} aria-hidden="true" /></button
            >
          </li>
        {/each}
      </ul>
      {#if planned.length}
        {@const interests = planned.map((card) => goalTitle(card)).join(", ")}
        <div class="planned-note" data-testid="configure-planned">
          <span>{interests} · {tr("wizard.preview.comingSoon")}</span>
          <InfoTip
            topic={interests}
            text={tr("wizard.goals.plannedConfigure")}
          />
        </div>
      {/if}
      {#if !longList}{@render addUseCase()}{/if}
    </aside>
  {/if}

  <section
    class="stage"
    bind:this={stage}
    tabindex="-1"
    aria-label={current ? goalTitle(current) : heading}
  >
    {#if current}
      {#key current.id}
        <CreationGoalCard
          card={current}
          bind:config
          {runtimeCatalog}
          {reviewMode}
          {onGoalChange}
          {onSettingChange}
          {hardware}
          expanded={editing === current.id}
          completed={completed.includes(current)}
          hasNext={shown.some(
            (item) => item !== current && !completed.includes(item),
          )}
          showAllDone={allDone && shown.length > 1}
          single={!!single}
          oncustomize={customize}
          oncomplete={() => finish(current)}
          {smartHomeRecommendation}
          {detectedExistingApps}
          {onAdoptExistingApp}
          {onOverrideExistingApp}
          {stackChoices}
        />
      {/key}
    {/if}
  </section>
  {#if homelab || capacityHint}
    <!-- Keep this subtree mounted across resizes so open settings and
         keyboard focus survive the switch between one and two columns. -->
    <div class="extras">
      {@render homelab?.()}
      {#if capacityHint}
        <CapacityHint
          hint={capacityHint}
          onsize={onCapacitySize}
          onomit={onCapacityOmit}
        />
      {/if}
    </div>
  {/if}
</div>

<style>
  .goals-heading,
  .configure {
    width: 100%;
    max-width: 1180px;
    margin-inline: auto;
  }
  .goals-heading.single,
  .configure.single {
    max-width: 820px;
  }
  .goals-heading,
  .title,
  .carousel {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .goals-heading {
    justify-content: space-between;
    flex-wrap: wrap;
    margin-bottom: clamp(8px, 1.3dvh, 16px);
  }
  h2 {
    font-size: clamp(21px, 2vw, 28px);
    font-weight: 600;
    letter-spacing: -0.035em;
    line-height: 1.2;
    margin: 0;
    text-wrap: balance;
  }

  /* The list on the left, the stage on the right; both keep their place
     while the person walks through the choice. */
  .configure {
    /* Keep the active edge visible without shading the adjacent choices. */
    --kf-card-selected-glow: 0 2px 12px
      color-mix(in oklab, var(--primary) 11%, transparent);
    --kf-card-hover-lift: none;
    --kf-card-radius: var(--radius-card, 14px);
    display: grid;
    grid-template-columns: clamp(220px, 27%, 300px) minmax(0, 1fr);
    gap: 20px;
    align-items: start;
  }
  .configure.compact,
  .configure.single {
    grid-template-columns: minmax(0, 1fr);
  }
  .configure:not(.compact, .single):has(> .extras) {
    grid-template-rows: auto 1fr;
    row-gap: 10px;
  }
  .configure:not(.compact, .single, .longList):has(> .extras) .stage {
    grid-column: 2;
    grid-row: 1 / 3;
  }
  /* Keep the shared settings in view when the list is taller than the
     package. Both remain in their normal keyboard order. */
  .longList .chosen {
    grid-row: 1 / 3;
    gap: 6px;
  }
  .longList .add {
    margin-inline-start: auto;
    padding: 8px;
  }
  .longList ul:not([hidden]) {
    gap: 3px;
  }
  .chosen,
  .extras {
    min-width: 0;
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 10px;
  }
  .chosen-title {
    display: flex;
    align-items: center;
    gap: 8px;
    margin: 0;
    font-size: 13px;
    font-weight: 600;
    color: var(--muted-foreground);
  }
  .chosen-title bdi {
    padding: 1px 8px;
    border: 1px solid var(--border);
    border-radius: 999px;
    letter-spacing: 0;
    font-variant-numeric: tabular-nums;
  }
  ul:not([hidden]) {
    display: grid;
    gap: 8px;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  li {
    position: relative;
    min-width: 0;
  }
  /* The check belongs to Open. Only the separate cross removes a card. */
  .row-open,
  .remove {
    position: absolute;
    inset-block: 0;
    display: flex;
    align-items: center;
    z-index: 1;
    cursor: pointer;
    color: var(--muted-foreground);
  }
  .row-open {
    inset-inline: 0 40px;
    justify-content: flex-end;
    border-radius: var(--radius-lg, 12px);
    background: transparent;
  }
  .remove {
    inset-inline-end: 0;
    inline-size: 40px;
    justify-content: center;
    border-radius: var(--radius-control, 10px);
  }
  .remove:hover {
    color: var(--destructive);
    background: color-mix(in oklab, var(--destructive) 6%, transparent);
  }
  .done {
    color: color-mix(in oklab, var(--success) 70%, var(--foreground));
  }
  /* A painting the shared art lacks (use-case-art.ts) lies behind its glyph. */
  li[data-local-art] :global(.kf-uc-art) {
    background: var(--local-art) center 55% / cover no-repeat;
  }
  li[data-local-art] :global(.kf-uc-art > svg) {
    visibility: hidden;
  }
  li :global(.kf-uc-enhanced) {
    pointer-events: none;
  }
  li :global(.kf-uc-enhanced-selection) {
    display: none;
  }
  li :global(.kf-uc-enhanced[data-layout="row"] .kf-uc-enhanced-main) {
    grid-template-columns: var(--thumb, 44px) minmax(0, 1fr);
    grid-template-areas: "visual copy";
    gap: 10px;
    padding-block: 10px;
    padding-inline: 10px 64px;
  }
  li :global(.kf-uc-enhanced[data-layout="row"] .kf-uc-enhanced-visual) {
    width: var(--thumb, 44px);
    height: var(--thumb, 44px);
  }
  .dense li :global(.kf-uc-enhanced[data-layout="row"] .kf-uc-enhanced-desc) {
    display: none;
  }
  .dense li :global(.kf-uc-enhanced[data-layout="row"] .kf-uc-enhanced-main) {
    padding-block: 6px;
  }
  .dense:not([hidden]) {
    gap: 6px;
  }
  .many:not([hidden]) {
    --thumb: 30px;
    gap: 4px;
  }
  .many li :global(.kf-uc-enhanced[data-layout="row"] .kf-uc-enhanced-main) {
    padding-block: 4px;
    padding-inline-start: 6px;
    gap: 7px;
    min-height: 40px;
  }
  .many li :global(.kf-uc-enhanced[data-layout="row"] .kf-uc-enhanced-name) {
    font-size: 0.84375rem;
  }
  li:not(.current) :global(.kf-uc-enhanced) {
    opacity: 0.9;
  }
  .planned-note {
    display: flex;
    align-items: center;
    gap: 4px;
    margin: 0;
    font-size: 12px;
    line-height: 1.45;
    color: var(--muted-foreground);
  }
  .add {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 8px;
    padding: 10px 14px;
    border: 1px dashed var(--border);
    border-radius: var(--radius-lg, 12px);
    color: var(--muted-foreground);
    font-size: 13px;
    font-weight: 550;
    cursor: pointer;
  }
  .add:hover {
    color: var(--foreground);
    border-color: var(--primary);
  }
  .add:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }

  .stage {
    min-width: 0;
    scroll-margin-block: 16px;
  }
  .stage:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
    border-radius: var(--kf-card-radius);
  }
  .arrow {
    display: grid;
    place-items: center;
    width: 40px;
    height: 40px;
    flex: none;
    border: 1px solid var(--border);
    border-radius: 50%;
    background: var(--card);
    color: var(--foreground);
    box-shadow: 0 1px 4px color-mix(in oklch, var(--foreground) 8%, transparent);
    cursor: pointer;
    transition:
      border-color 120ms ease,
      opacity 120ms ease;
  }
  .arrow:hover:not(:disabled) {
    border-color: var(--primary);
  }
  .arrow:disabled {
    opacity: 0.35;
    cursor: not-allowed;
  }
  .arrow:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  :global(html[dir="rtl"]) .arrow :global(svg) {
    transform: scaleX(-1);
  }
  .position {
    margin: 0;
    text-align: center;
    font-size: 12px;
    color: var(--muted-foreground);
    font-variant-numeric: tabular-nums;
  }

  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }

  .compact {
    container: configure / inline-size;
    gap: 10px;
  }
  @media (max-width: 540px) {
    .goals-heading {
      margin-bottom: 6px;
    }
  }
  .compact .chosen {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 12px;
  }
  @container configure (max-width: 540px) {
    .compact .planned-note {
      order: 1;
    }
  }
  @container configure (max-width: 355px) {
    .compact .add span {
      display: none;
    }
    .compact .chosen .add {
      width: 44px;
      min-height: 44px;
    }
  }
  .compact .chosen-title {
    min-height: 36px;
    color: var(--foreground);
    cursor: pointer;
  }
  .chosen-title[aria-expanded="true"] :global(svg) {
    transform: rotate(180deg);
  }
  .compact ul {
    flex-basis: 100%;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 220px), 1fr));
  }
  .compact .add {
    margin-inline-start: auto;
    padding: 7px 10px;
    min-height: 36px;
  }
</style>
