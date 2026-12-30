<script lang="ts">
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import WizardFieldError from "./WizardFieldError.svelte";
  import type { Snippet } from "svelte";
  import { UseCaseOrb } from "@kombiverselabs/ui/usecase";
  import type { CreationGoal } from "#lib/wizard/creationGoals.js";
  import { goalSummary, goalTitle } from "#lib/wizard/creationGoalText.js";
  import type { GoalConfigKey } from "#lib/wizard/index.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { GoalsSlice } from "#lib/creation/core/index.js";
  import CapacityHint from "./CapacityHint.svelte";
  import { TEMPLATE_ICONS } from "./template-icons.js";
  import { localUseCaseArt } from "./use-case-art.js";
  import type { CreationTemplateIcon } from "#lib/wizard/creationTemplates.js";
  import type {
    CapacityHint as CapacityHintModel,
    CapacitySize,
  } from "#lib/wizard/capacity-view.js";

  /**
   * Step 1, first stage: the choice. Every use case is one small, fixed
   * round orb with its name and a short line of what it means. Choosing
   * changes only its look, so nothing moves; the setup of the chosen ones is
   * the next stage.
   */
  let {
    cards,
    config,
    reviewMode = false,
    installedGoals = [],
    onGoalChange,
    templates,
    ring,
    capacityHint,
    onCapacitySize,
    onCapacityOmit,
  }: {
    /** Available use cases first, then the ones coming soon. */
    cards: CreationGoal[];
    config: GoalsSlice;
    reviewMode?: boolean;
    /** Use cases the homelab already runs: shown as installed, never chosen again. */
    installedGoals?: readonly string[];
    onGoalChange: (goal: GoalConfigKey, value: boolean) => void;
    /** The template row above the use cases. */
    templates?: Snippet;
    /** A chosen use case held by profiles that are on: their colours. */
    ring?: (card: CreationGoal) =>
      | {
          gradient: string;
          label: string;
          marks?: {
            id: string;
            icon: CreationTemplateIcon;
            surface: string;
            accent: string;
            on: string;
          }[];
        }
      | undefined;
    capacityHint?: CapacityHintModel;
    onCapacitySize?: (size: CapacitySize) => void;
    onCapacityOmit?: (goal: string) => void;
  } = $props();

  const headingId = $props.id();
  const goalsField = useWizardField("goals");
  const appearance = useCreationContext().appearance;
  const selectedCount = $derived(cards.filter(isSelected).length);

  function isInstalled(card: CreationGoal) {
    return installedGoals.includes(card.id);
  }
  function isSelected(card: CreationGoal) {
    return (
      !isInstalled(card) &&
      !!card.question &&
      config.goals?.[card.question.configKey] === true
    );
  }
  function selectable(card: CreationGoal) {
    return card.availability === "available" || card.availability === "planned";
  }
  function planState(card: CreationGoal) {
    if (!selectable(card)) return "unavailable" as const;
    // Installed reads as chosen and locked: it is in the homelab already.
    if (isInstalled(card)) return "required" as const;
    return isSelected(card) ? ("included" as const) : ("available" as const);
  }
  function toggle(card: CreationGoal, next: boolean) {
    if (isInstalled(card)) return;
    if (card.question && selectable(card))
      onGoalChange(card.question.configKey, next);
  }
  function selectionLabel(card: CreationGoal) {
    if (isInstalled(card))
      return `${goalTitle(card)} · ${tr("wizard.goals.installed")}`;
    if (card.availability === "planned")
      return [
        goalTitle(card),
        tr("wizard.preview.comingSoon"),
        tr(
          isSelected(card)
            ? "wizard.goals.removeInterest"
            : "wizard.goals.saveInterest",
        ),
        tr("wizard.goals.notInThisRelease"),
      ].join(" · ");
    return `${tr(isSelected(card) ? "wizard.goals.remove" : "wizard.goals.add")} ${goalTitle(card)}`;
  }
  function testId(card: CreationGoal) {
    if (!selectable(card)) return `preview-coming-${card.id}`;
    return reviewMode ? `preview-goal-${card.id}` : card.question?.testId;
  }
  function summary(card: CreationGoal) {
    // Both upcoming states share a caption. Only a planned goal can be saved.
    if (card.availability !== "available")
      return tr("wizard.preview.comingSoon");
    return isInstalled(card) ? tr("wizard.goals.installed") : goalSummary(card);
  }
</script>

<header class="goals-heading">
  <div>
    <p class="eyebrow">{tr("wizard.preview.eyebrow")}</p>
    <h2 id={headingId}>{tr("wizard.preview.title")}</h2>
    <p class="intro">{tr("wizard.preview.subtitle")}</p>
  </div>
  <div class="heading-side">
    <span class="selection-count" role="status" aria-live="polite">
      <strong>{selectedCount}</strong>
      {tr("wizard.preview.selectionCount")}
    </span>
  </div>
</header>

{@render templates?.()}

{#if capacityHint}
  <CapacityHint
    hint={capacityHint}
    onsize={onCapacitySize}
    onomit={onCapacityOmit}
  />
{/if}

<WizardFieldError field={goalsField} />
<div
  class="pick-grid"
  role="group"
  aria-labelledby={headingId}
  aria-describedby={goalsField.describedBy()}
  data-testid="creation-goals-pick"
>
  {#each cards as card, index (card.id)}
    <!-- The wrapper carries the card's test id and plan for journeys. -->
    {@const profileRing = ring?.(card)}
    {@const localArt = localUseCaseArt(card.id, $appearance === "dark")}
    <div
      class="pick-orb"
      data-testid={testId(card)}
      data-plan={planState(card)}
      data-planned={card.availability === "planned" ? "true" : undefined}
      data-profiles={profileRing ? "true" : undefined}
      data-local-art={localArt ? "true" : undefined}
      style:--profile-ring={profileRing?.gradient}
      style:--local-art={localArt}
      title={profileRing?.label ??
        (card.availability === "planned" ? goalSummary(card) : undefined)}
    >
      {#if profileRing?.marks?.length}
        <!-- The profiles holding it, by icon: not colour alone. -->
        <span class="profile-marks" aria-hidden="true">
          {#each profileRing.marks as mark (mark.id)}
            {@const MarkIcon = TEMPLATE_ICONS[mark.icon]}
            <span
              class="profile-mark"
              style:--mark-surface={mark.surface}
              style:--mark-accent={mark.accent}
              style:--mark-on={mark.on}><MarkIcon size={11} /></span
            >
          {/each}
        </span>
      {/if}
      <UseCaseOrb
        name={goalTitle(card)}
        summary={summary(card)}
        art={card.id}
        dark={$appearance === "dark"}
        planState={planState(card)}
        unavailableReason={tr("wizard.preview.comingSoonHint")}
        priority={index < 8}
        aria-label={selectable(card)
          ? [selectionLabel(card), profileRing?.label]
              .filter(Boolean)
              .join(" · ")
          : `${goalTitle(card)} · ${tr("wizard.preview.comingSoon")}`}
        onToggle={(next) => toggle(card, next)}
      />
    </div>
  {/each}
</div>

<style>
  .goals-heading {
    display: flex;
    justify-content: space-between;
    align-items: flex-end;
    gap: 24px;
    padding-block: 10px 8px;
  }
  .eyebrow {
    font-size: 10px;
    font-weight: 650;
    text-transform: uppercase;
    letter-spacing: 0.12em;
    color: var(--primary);
    margin: 0 0 6px;
  }
  h2 {
    font-size: clamp(25px, 2.4vw, 32px);
    font-weight: 600;
    letter-spacing: -0.035em;
    line-height: 1.15;
    margin: 0;
    text-wrap: balance;
  }
  .intro {
    max-width: 72ch;
    margin: 12px 0 0;
    font-size: 14px;
    line-height: 1.6;
    color: var(--muted-foreground);
  }
  .heading-side {
    display: flex;
    align-items: center;
    gap: 14px;
    margin-bottom: 3px;
  }
  .selection-count {
    color: var(--muted-foreground);
    font-size: 12px;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  .selection-count strong {
    color: var(--foreground);
  }
  /* Orbs: one calm, fixed grid; six to a row on a desktop. */
  .pick-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(132px, 1fr));
    gap: 18px 8px;
    padding: 8px 0 4px;
  }
  .pick-orb {
    position: relative;
    display: flex;
    justify-content: center;
    min-width: 0;
  }
  /* A painting the shared art lacks sits behind its glyph, inside the disc,
     so the disc's muting, ring and check mark still apply. */
  .pick-orb[data-local-art] :global(.kf-uc-art) {
    background: var(--local-art) center 35% / cover no-repeat;
  }
  .pick-orb[data-local-art] :global(.kf-uc-art > svg) {
    visibility: hidden;
  }
  .profile-marks {
    position: absolute;
    top: 4px;
    inset-inline-end: calc(50% - 46px);
    z-index: 1;
    display: flex;
    gap: 2px;
    pointer-events: none;
  }
  .profile-mark {
    display: inline-grid;
    place-items: center;
    width: 18px;
    height: 18px;
    border-radius: 50%;
    border: 1.5px solid var(--mark-accent);
    background: var(--mark-surface);
    color: var(--mark-on);
  }
  .pick-orb :global(.kf-uc-orb-summary) {
    display: block;
    -webkit-line-clamp: unset;
    line-clamp: unset;
    overflow: visible;
    max-width: 100%;
  }
  /* A chosen use case that profiles hold wears their colours as its ring, in
     equal parts, in place of the single primary ring. */
  .pick-orb[data-profiles]
    :global(.kf-uc-orb[aria-pressed="true"] .kf-uc-orb-disc) {
    box-shadow: 0 6px 16px
      color-mix(in oklch, var(--foreground) 14%, transparent);
  }
  .pick-orb[data-profiles] :global(.kf-uc-orb-disc::before) {
    content: "";
    position: absolute;
    inset: -6px;
    border-radius: 50%;
    background: var(--profile-ring);
    -webkit-mask: radial-gradient(
      farthest-side,
      transparent calc(100% - 3px),
      #000 calc(100% - 3px)
    );
    mask: radial-gradient(
      farthest-side,
      transparent calc(100% - 3px),
      #000 calc(100% - 3px)
    );
    pointer-events: none;
  }

  /* Hosted in another product the choice fits one screen: a tighter heading
     and smaller orbs, the same elements in the same places. */
  :global([data-creation-hosted]) .goals-heading {
    padding-block: 0 4px;
  }
  :global([data-creation-hosted]) h2 {
    font-size: clamp(21px, 1.9vw, 26px);
  }
  :global([data-creation-hosted]) .intro {
    margin-top: 6px;
    font-size: 13px;
    line-height: 1.45;
  }
  /* A short frame (a laptop with the host's bars) keeps the heading only. */
  @media (max-height: 680px) {
    :global([data-creation-hosted]) .intro {
      display: none;
    }
  }
  :global([data-creation-hosted]) .pick-grid {
    grid-template-columns: repeat(auto-fill, minmax(112px, 1fr));
    gap: 6px 6px;
    padding-top: 2px;
  }
  :global([data-creation-hosted]) .pick-orb :global(.kf-uc-orb) {
    --kf-uc-orb-size: 68px;
    padding-block: 4px 2px;
  }
  @media (max-height: 620px) {
    :global([data-creation-hosted]) .pick-orb :global(.kf-uc-orb) {
      --kf-uc-orb-size: 56px;
    }
  }
  @media (max-width: 640px) {
    .goals-heading {
      flex-wrap: wrap;
      gap: 8px;
    }
    .goals-heading > div:first-child {
      flex: 1 0 100%;
    }
    .heading-side {
      margin-inline-start: auto;
    }
    .pick-grid {
      grid-template-columns: repeat(auto-fill, minmax(104px, 1fr));
    }
  }
</style>
