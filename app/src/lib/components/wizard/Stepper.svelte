<!--
  Stepper Component

  Displays wizard progress as an ordered list of steps and the navigation
  buttons (Back/Next/Create) on the same line.

  A blocked forward control is focusable and explains its state to assistive
  technology. Activating it takes the person to the actual question.

  Steps the person already reached are buttons (`reachableSteps`), so any of
  them is one click away; a step not reached yet names why it is locked.
-->
<script lang="ts">
  import type { WizardStep } from "#lib/wizard/types.js";
  import { tr } from "#lib/i18n.svelte.js";

  interface Props {
    steps: WizardStep[];
    disabledStepReasons?: Record<number, string>;
    currentStep: number;
    canGoNext?: boolean;
    canDeploy?: boolean;
    showDeploy?: boolean;
    isDeploying?: boolean;
    deployLabel?: string;
    deployingLabel?: string;
    /** Accessible explanation while blocked. The visible message belongs to the field. */
    blockedReason?: string;
    /** A stage of the current step lies behind it, so Back shows even on
     * the first step (step 1 configuration returns to its choice). */
    innerBack?: boolean;
    /** A stage of the current step lies ahead, so forward is Next even on
     * the last step (step 1 choice opens its configuration first). */
    innerForward?: boolean;
    onprev?: () => void;
    onnext?: () => void;
    ondeploy?: () => void;
    /** Steps that open with a click on their indicator. */
    reachableSteps?: number[];
    /** One line about what a reached step holds. */
    stepSummaries?: Record<number, string>;
    onselect?: (stepId: number) => void;
    navigationOnly?: boolean;
    /** A frame that must fit one screen: less room around the bar. */
    dense?: boolean;
  }

  let {
    steps,
    disabledStepReasons = {},
    stepSummaries = {},
    currentStep,
    canGoNext = true,
    canDeploy = false,
    showDeploy = true,
    isDeploying = false,
    deployLabel,
    deployingLabel,
    blockedReason = "",
    innerBack = false,
    innerForward = false,
    onprev,
    onnext,
    ondeploy,
    reachableSteps = [],
    onselect,
    navigationOnly = false,
    dense = false,
  }: Props = $props();

  const id = $props.id();
  const activeSteps = $derived(
    steps.filter((step) => !disabledStepReasons[step.id]),
  );
  const isFirstStep = $derived(currentStep === activeSteps[0]?.id);
  const isLastStep = $derived(currentStep === activeSteps.at(-1)?.id);
  const currentPosition = $derived(
    Math.max(
      1,
      activeSteps.findIndex((step) => step.id === currentStep) + 1,
    ),
  );
  const currentLabel = $derived(
    steps.find((step) => step.id === currentStep)?.label ?? "",
  );
  // The footer repeats the navigation controls; its test ids stay distinct so
  // wizard-back/-next/-create each name exactly one control.
  const controlTestIdPrefix = $derived(
    navigationOnly ? "wizard-footer" : "wizard",
  );
  const offersDeploy = $derived(isLastStep && !innerForward);
  const forwardBlocked = $derived(
    offersDeploy ? !canDeploy : !canGoNext,
  );
  const explanationId = $derived(
    forwardBlocked && blockedReason ? `${id}-guidance` : undefined,
  );
  const forwardClasses =
    "inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium disabled:pointer-events-none disabled:opacity-50 aria-disabled:cursor-not-allowed aria-disabled:opacity-50";
</script>

<div
  class="flex w-full min-w-0 gap-3 border-border sm:items-center sm:justify-between sm:gap-4 {navigationOnly
    ? dense
      ? 'launcher-clear-controls mt-3 border-t pt-3 flex-row'
      : 'launcher-clear-controls mt-10 border-t pt-6 flex-row'
    : dense
      ? 'mb-3 shrink-0 flex-col border-b pb-3 sm:flex-row'
      : 'mb-6 flex-col border-b pb-4 sm:mb-8 sm:flex-row sm:pb-6'}"
  class:wizard-progress={!navigationOnly}
  class:compact-progress={!navigationOnly && dense}
  class:with-submit={!navigationOnly && offersDeploy && showDeploy}
  data-testid={navigationOnly ? "wizard-footer" : "wizard-stepper"}
>
  <!-- Back Button -->
  <div class="flex min-h-8 w-full items-center sm:w-auto sm:min-w-24 sm:shrink-0">
    {#if !isFirstStep || innerBack}
      <button
        type="button"
        onclick={onprev}
        aria-label={tr("wizard.navigation.back")}
        data-kx="control"
        class="direction inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
        data-testid={`${controlTestIdPrefix}-back`}
      >
        <span class="rtl:rotate-180" aria-hidden="true">←</span>
        <span class="word">{tr("wizard.navigation.back")}</span>
      </button>
    {/if}
  </div>

  <!-- Step Indicators -->
  {#if !navigationOnly}
    <nav
      class="@container min-w-0 flex-1 overflow-x-auto overscroll-contain px-0.5 py-1 sm:px-0"
      aria-label={tr("wizard.stepper.label")}
    >
      <ol class="flex min-w-0 items-center gap-1 sm:gap-2">
        {#each steps as step, idx (step.id)}
          {@const disabledReason = disabledStepReasons[step.id]}
          {@const state = disabledReason
            ? "inactive"
            : currentStep === step.id
              ? "current"
              : currentStep > step.id
                ? "complete"
                : "upcoming"}
          {@const reachable =
            Boolean(onselect) && !disabledReason && reachableSteps.includes(step.id)}
          <li
            class="flex min-w-0 items-center gap-1 sm:gap-2 {disabledReason
              ? 'opacity-45'
              : ''}"
            data-testid={`wizard-step-${step.id}`}
            data-state={state}
            data-reachable={reachable}
            aria-current={state === "current" ? "step" : undefined}
            title={disabledReason ||
              (state === "upcoming" && !reachable
                ? tr("wizard.stepper.locked")
                : stepSummaries[step.id] || undefined)}
          >
            {#if reachable}
              <button
                type="button"
                class="flex min-w-0 items-center gap-1 rounded-full pe-1 outline-none hover:opacity-80 focus-visible:ring-2 focus-visible:ring-ring sm:gap-2"
                aria-label={tr("wizard.stepper.goTo", { step: step.label })}
                aria-describedby={stepSummaries[step.id]
                  ? `${id}-summary-${step.id}`
                  : undefined}
                data-testid={`wizard-step-${step.id}-select`}
                onclick={() => onselect?.(step.id)}
              >
                {@render indicator(step, disabledReason, state)}
              </button>
            {:else}
              {@render indicator(step, disabledReason, state)}
            {/if}
            {#if idx < steps.length - 1}
              <span
                class="connector h-0.5 w-4 shrink-0 @2xl:w-8 {currentStep > step.id
                  ? 'bg-primary'
                  : 'bg-muted'}"
                aria-hidden="true"
              ></span>
            {/if}
          </li>
        {/each}
      </ol>
      <p class="sr-only">
        {tr("wizard.stepper.position", {
          current: currentPosition,
          total: activeSteps.length,
          step: currentLabel,
        })}
      </p>
    </nav>
  {/if}

  {#snippet indicator(
    step: WizardStep,
    disabledReason: string | undefined,
    state: string,
  )}
    <span
      class="flex h-7 w-7 shrink-0 items-center justify-center rounded-full text-sm font-bold transition-colors sm:h-8 sm:w-8 {!disabledReason &&
      currentStep >= step.id
        ? 'bg-primary text-primary-foreground'
        : 'bg-muted text-muted-foreground'}"
      aria-hidden="true"
    >
      {step.id}
    </span>
    <!-- A narrow bar (a phone, or the settings beside their list) shows the name
         of the current step and keeps the others available to assistive
         technology; a wider one shows all. -->
    <span
      class="step-caption text-sm {state === 'current'
        ? 'font-medium'
        : ''} {!disabledReason && currentStep >= step.id
        ? 'text-foreground'
        : 'text-muted-foreground'}"
    >
      {step.label}
      {#if stepSummaries[step.id] && !disabledReason}
        <span
          class="selection text-xs font-normal text-muted-foreground"
          id={`${id}-summary-${step.id}`}
          data-testid={`wizard-step-${step.id}-summary`}
        >
          {stepSummaries[step.id]}
        </span>
      {/if}
      {#if state === "complete"}
        <span class="sr-only">, {tr("wizard.stepper.completed")}</span>
      {:else if disabledReason}
        <span class="sr-only">: {disabledReason}</span>
      {/if}
    </span>
  {/snippet}

  <!-- Next/Deploy Button -->
  <div
    class="flex min-h-8 w-full flex-col items-end gap-1 sm:w-auto sm:min-w-24 sm:shrink-0"
  >
    {#if explanationId}
      <span hidden id={explanationId}>{blockedReason}</span>
    {/if}
    {#if !offersDeploy}
      <button
        type="button"
        onclick={onnext}
        aria-label={tr("wizard.navigation.next")}
        aria-disabled={forwardBlocked ? "true" : undefined}
        aria-describedby={explanationId}
        data-kx="control"
        data-variant="primary"
        class="direction {forwardClasses}"
        data-testid={`${controlTestIdPrefix}-next`}
      >
        <span class="word">{tr("wizard.navigation.next")}</span>
        <span class="rtl:rotate-180" aria-hidden="true">→</span>
      </button>
    {:else if showDeploy}
      <button
        type="button"
        onclick={ondeploy}
        disabled={isDeploying}
        aria-disabled={forwardBlocked ? "true" : undefined}
        aria-busy={isDeploying ? "true" : undefined}
        aria-describedby={explanationId}
        data-kx="control"
        data-variant="primary"
        class={forwardClasses}
        data-testid={`${controlTestIdPrefix}-create`}
      >
        {#if isDeploying}
          <svg class="animate-spin h-4 w-4" viewBox="0 0 24 24" aria-hidden="true">
            <circle
              class="opacity-25"
              cx="12"
              cy="12"
              r="10"
              stroke="currentColor"
              stroke-width="4"
              fill="none"
            />
            <path
              class="opacity-75"
              fill="currentColor"
              d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z"
            />
          </svg>
          {deployingLabel ?? tr("wizard.create.submitting")}
        {:else}
          {deployLabel ?? tr("wizard.create.submit")}
        {/if}
      </button>
    {/if}
  </div>
</div>

<style>
  /* Keep the first step reachable even if the labels exceed the row. */
  ol {
    justify-content: safe center;
  }
  /* Labels can give up space, but every position remains reachable. */
  .step-caption {
    min-width: 0;
    max-width: 10rem;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
    text-align: start;
  }
  .step-caption > .selection {
    display: block;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  @container (max-width: 56rem) {
    ol, li, li button {
      gap: 5px;
    }
    .connector {
      width: clamp(6px, 1.8cqi, 16px);
    }
  }
  @container (min-width: 34.01rem) {
    li:not(:has(.selection)) {
      flex-shrink: 0;
    }
    li:has(.selection) {
      flex: 0 1 13.5rem;
      max-width: max-content;
    }
  }
  @container (max-width: 42rem) {
    li button {
      padding-inline: 0;
    }
    .connector {
      width: 7px;
    }
  }
  @container (max-width: 34rem) {
    ol, li, li button {
      gap: 3px;
    }
    li:not([aria-current]) {
      flex-shrink: 0;
    }
    li:not([aria-current]) .step-caption {
      position: absolute;
      width: 1px;
      height: 1px;
      clip-path: inset(50%);
    }
  }
  @media (min-width: 40rem) and (max-height: 48rem) {
    .compact-progress {
      padding-block-end: 6px;
      margin-block-end: 8px;
    }
  }
  /* Use labelled arrows beside the progress row on a phone. Keep the final
     submission and navigation-only footer buttons fully written out. */
  @media (max-width: 39.99rem) {
    .wizard-progress {
      display: grid;
      grid-template-columns: 38px minmax(0, 1fr) 38px;
      align-items: center;
      gap: 4px;
      padding-bottom: 6px;
      margin-bottom: 8px;
    }
    .wizard-progress .direction {
      width: 38px;
      height: 38px;
      padding: 0;
      font-size: 18px;
    }
    .wizard-progress .direction .word {
      display: none;
    }
    .wizard-progress.with-submit {
      grid-template-columns: 38px minmax(0, 1fr);
    }
    .with-submit > div:last-child {
      grid-column: 1 / -1;
    }
  }
  @media (max-width: 22.5rem) {
    .wizard-progress {
      grid-template-columns: 38px minmax(0, 1fr);
    }
    .wizard-progress nav {
      grid-column: 1 / -1;
      grid-row: 2;
    }
    .wizard-progress > div:last-child {
      grid-row: 1;
      grid-column: 2;
    }
  }
</style>
