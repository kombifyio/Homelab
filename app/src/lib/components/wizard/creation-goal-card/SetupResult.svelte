<script lang="ts">
  import {
    AlertTriangle,
    ChevronDown,
    ClipboardList,
    Pencil,
    Server,
  } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import type { UseCaseCatalogComponent } from "#lib/api/useCaseCatalog.js";
  import { brandDomainForTool } from "#lib/brand-logo.js";
  import BrandLogoIcon from "../../BrandLogoIcon.svelte";
  import BrandLogoScope from "../../BrandLogoScope.svelte";
  import ServiceInfo from "./ServiceInfo.svelte";
  import { servicePreview } from "./service-preview.js";
  import { shouldShowDetailTip } from "./goal-card-helpers.js";
  import type { CreationGoal } from "#lib/wizard/creationGoals.js";
  import { goalSummary, goalTitle } from "#lib/wizard/creationGoalText.js";
  import type { GoalResult } from "./setup-result.js";

  let {
    card,
    result,
    example = false,
    inGuide = false,
    oninfo,
    onedit,
    onremove,
  }: {
    card: CreationGoal;
    result: GoalResult;
    example?: boolean;
    inGuide?: boolean;
    /** The initial package summary provides app inspection without editing. */
    oninfo?: (app: UseCaseCatalogComponent, trigger: HTMLButtonElement) => void;
    onedit?: () => void;
    onremove?: () => void;
  } = $props();

  const alert = $derived(
    result.needsDecision || (!result.saved && result.blocked),
  );
  const title = $derived(goalTitle(card));
  const status = $derived(tr(`wizard.result.state.${result.state}`));
  const packageLabel = $derived(
    result.state === "planned"
      ? status
      : tr("wizard.goals.configure.suggested"),
  );
  const summaryText = $derived.by(() => {
    const app = result.packageApps.find(
      (item) => item.role === "primary" || item.role === "alternative",
    );
    if (!app || result.preference || result.dedicated)
      return result.household?.title ?? goalSummary(card);
    if (
      card.id === "ai" &&
      result.packageApps.some((item) => item.id === "open-webui")
    )
      return tr("wizard.goals.configure.chat");
    return servicePreview(card.id, app).description || goalSummary(card);
  });
  const check = $derived(tr(`wizard.result.server.${result.server}`));
  let details: HTMLDetailsElement;
  let summary: HTMLElement;

  function resume() {
    details.open = false;
    summary.focus();
  }
</script>

{#if oninfo && !result.saved}
  <div class="package" data-testid="configure-package">
    <p>{summaryText}</p>
    {#if result.packageApps.length}
      <ul aria-label={packageLabel}>
        <li class="label" aria-hidden="true">{packageLabel}</li>
        {#each result.packageApps as app (app.id)}
          <li>
            <ServiceInfo
              useCase={card.id}
              service={app}
              status={packageLabel}
              {oninfo}
              collapsed
            >
              <BrandLogoScope domain={brandDomainForTool(app.id, app.name)}>
                <BrandLogoIcon class="h-5 w-5" fallbackLabel={app.name} />
              </BrandLogoScope>
              <bdi>{app.name}</bdi>
            </ServiceInfo>
          </li>
        {/each}
      </ul>
    {/if}
  </div>
{/if}
<div
  class="outcome"
  class:alert
  class:final={Boolean(onedit)}
  data-testid={`setup-result-${card.id}`}
  data-state={result.state}
>
  <details bind:this={details}>
    <summary bind:this={summary}>
      {#if alert}
        <AlertTriangle size={16} aria-hidden="true" />
      {:else}
        <ClipboardList size={16} aria-hidden="true" />
      {/if}
      <span class="overview" aria-live="polite" aria-atomic="true">
        {#if onedit}<strong>{title}</strong>{/if}
        {#if !oninfo && result.household}<strong
            >{result.household.title}</strong
          >{/if}
        <span class="status"
          >{oninfo && (result.state === "example" || result.state === "planned")
            ? tr("wizard.goals.configure.details")
            : status}</span
        >
        {#if !oninfo && result.apps.length}<bdi>{result.apps.join(" · ")}</bdi
          >{/if}
        {#if !oninfo && result.localChoices.length}
          <span>
            <span class="sr-only">{tr("wizard.goals.configure.list")}</span>
            <bdi>{result.localChoices.join(" · ")}</bdi>
          </span>
        {/if}
        {#if result.preference && !result.saved}
          <span>{tr("wizard.result.wish", { app: result.preference })}</span>
        {/if}
        {#if !example && !result.saved}
          <span class="check" class:warning={result.blocked}>
            <Server size={13} aria-hidden="true" />{check}
          </span>
        {/if}
      </span>
      <ChevronDown class="indicator" size={16} aria-hidden="true" />
    </summary>
    <div class="explanation">
      {#if oninfo && result.household}<strong>{result.household.title}</strong
        >{/if}
      {#if !result.household}<strong>{goalSummary(card)}</strong>{/if}
      {#if result.saved}
        {#if !result.needsDecision}<p>
            {tr("wizard.goals.plannedConfigure")}
          </p>{/if}
      {:else}
        <dl>
          {#if result.recorded.length}
            <div>
              <dt>{tr("wizard.result.onlyRecorded")}</dt>
              <dd>{result.recorded.join(" · ")}</dd>
            </div>
          {/if}
          <div>
            <dt>{tr("wizard.bootstrapLevels.title")}</dt>
            <dd>
              {result.depth}
              {#if result.level}
                · {tr(`wizard.result.depth.${result.level}`)}
              {/if}
            </dd>
          </div>
          <div>
            <dt>{tr("wizard.step.access")}</dt>
            <dd>
              {result.access}{#if result.household}
                · {result.household.access}{/if}
            </dd>
          </div>
          {#if !example && result.target !== "none"}
            <div>
              <dt>{tr("wizard.step.server")}</dt>
              <dd>{tr(`wizard.result.target.${result.target}`)}</dd>
            </div>
          {/if}
          {#if result.after.length}
            <div>
              <dt>{tr("wizard.firstSteps.step")}</dt>
              <dd>{result.after.join(" · ")}</dd>
            </div>
          {/if}
          {#if result.household}
            <div>
              <dt>{tr("wizard.result.remaining")}</dt>
              <dd>
                <ul class="list-disc ps-4">
                  {#each result.household.next as action, index (index)}
                    <li>{action}</li>
                  {/each}
                </ul>
              </dd>
            </div>
          {/if}
        </dl>
        {#if result.manualDisk}<p>{tr("wizard.result.separateDisk")}</p>{/if}
        {#if oninfo && shouldShowDetailTip(card) && card.question?.tipKey}
          <p>{tr(card.question.tipKey)}</p>
        {/if}
        <p>
          {tr(example ? "wizard.appInfo.previewOnly" : "wizard.result.confirm")}
        </p>
        {#if inGuide && !alert}
          <button type="button" class="edit resume" onclick={resume}>
            <Pencil size={14} aria-hidden="true" />{tr(
              "wizard.goals.configure.tab",
            )}
          </button>
        {/if}
      {/if}
    </div>
  </details>
  {#if result.downgraded}
    <p
      class="reason"
      role="status"
      data-testid={`setup-depth-notice-${card.id}`}
    >
      {tr("wizard.bootstrapLevels.downgrade", { useCase: title })}
    </p>
  {/if}
  <!-- An open Home Assistant question stands right below and says it itself. -->
  {#if result.needsDecision && !result.originOpen}
    <p class="reason" role="alert" tabindex="-1">
      {#if result.issue}
        {tr(result.issue)}
      {:else if result.saved}
        {tr("wizard.result.invalidInterest")}
      {:else if result.dedicated}
        {tr("wizard.result.dedicated")}
      {:else if result.missing}
        {tr("wizard.result.missing")}
      {:else}
        {tr("wizard.result.invalidChoice")}
      {/if}
    </p>
    {#if onremove && !result.issue && (result.saved || (!result.dedicated && !result.missing))}
      <button type="button" class="edit" onclick={onremove}>
        {tr(
          result.saved ? "wizard.goals.removeInterest" : "wizard.goals.remove",
        )}
      </button>
    {/if}
  {/if}
  {#if onedit}
    <button
      type="button"
      class="edit"
      aria-label={`${tr("common.edit")} · ${title}`}
      onclick={onedit}
    >
      <Pencil size={14} aria-hidden="true" />{tr("common.edit")}
    </button>
  {/if}
</div>

<style>
  .package {
    display: grid;
    gap: 0.625rem;
    overflow-wrap: anywhere;
    font-size: 1rem;
    line-height: 1.4;
  }
  .package p {
    color: var(--foreground);
    font-weight: 500;
    text-wrap: pretty;
  }
  .package .label {
    color: var(--muted-foreground);
    font-size: 0.8125rem;
    font-weight: 550;
  }
  .package ul,
  .package li {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    min-inline-size: 0;
  }
  .package ul {
    flex-wrap: wrap;
    list-style: none;
    padding: 0;
    margin: 0;
  }
  .package li:not(.label) {
    max-width: 100%;
  }
  .package bdi {
    min-inline-size: 0;
    font-size: 0.875rem;
    font-weight: 550;
    line-height: 1.25;
    color: var(--foreground);
  }
  @container goal-card (max-width: 22rem) {
    .package,
    .package ul {
      gap: 6px;
    }
  }
  @container goal-card (max-width: 29rem) {
    .package {
      font-size: 0.9375rem;
    }
    .package .label {
      flex-basis: 100%;
    }
  }
  .outcome {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    gap: 0.125rem 0.5rem;
    padding-inline: 0.625rem;
    border-radius: var(--radius, 0.75rem);
    background: color-mix(in oklab, var(--primary) 5%, var(--card));
    color: var(--foreground);
    font-size: 0.8125rem;
    line-height: 1.4;
    overflow-wrap: anywhere;
  }
  .alert {
    background: color-mix(in oklab, var(--warning, #d97706) 10%, var(--card));
    box-shadow: inset 0 0 0 1px
      color-mix(in oklab, var(--warning, #d97706) 45%, transparent);
  }
  details {
    flex: 1 1 20rem;
    min-inline-size: 0;
  }
  summary,
  .edit,
  .check,
  .overview {
    display: flex;
    gap: 0.2rem 0.5rem;
    align-items: center;
  }
  summary,
  .edit {
    min-block-size: 2.25rem;
    padding-block: 0.45rem;
    cursor: pointer;
    list-style: none;
    border-radius: 0.375rem;
  }
  summary::-webkit-details-marker {
    display: none;
  }
  .outcome :global(svg) {
    flex-shrink: 0;
  }
  details[open] :global(.indicator) {
    transform: rotate(180deg);
  }
  .overview {
    min-inline-size: 0;
    flex: 1;
    flex-wrap: wrap;
  }
  .status,
  .edit {
    color: var(--primary);
    font-weight: 600;
  }
  .overview strong + .status {
    border-inline-start: 1px solid var(--border);
    padding-inline-start: 0.5rem;
  }
  .edit {
    padding-inline: 0.375rem;
  }
  .edit:hover,
  summary:hover .status {
    text-decoration: underline;
  }
  .check {
    color: var(--muted-foreground);
    margin-inline-start: auto;
    gap: 0.25rem;
  }
  .warning,
  .alert .status {
    color: var(--foreground);
    font-weight: 600;
  }
  summary:focus-visible,
  .edit:focus-visible {
    outline: 2px solid var(--ring, var(--primary));
    outline-offset: 2px;
  }
  .explanation {
    display: grid;
    gap: 0.375rem;
    padding-block: 0.375rem 0.75rem;
    border-top: 1px solid var(--border);
  }
  .explanation dl {
    display: grid;
    gap: 0.25rem;
  }
  .resume {
    justify-self: start;
  }
  .explanation dl > div {
    display: flex;
    flex-wrap: wrap;
    gap: 0.125rem 0.625rem;
  }
  dt {
    flex: 0 1 9rem;
    color: var(--muted-foreground);
  }
  dd {
    flex: 1 1 14rem;
    margin: 0;
  }
  p {
    color: var(--muted-foreground);
    margin: 0;
  }
  .reason {
    flex-basis: 100%;
    color: var(--foreground);
    padding-block-end: 0.5rem;
  }
  .final .overview > strong:first-child {
    flex-basis: 100%;
  }
  .final .edit {
    min-block-size: 2.75rem;
  }
  @media (pointer: coarse) {
    summary,
    .edit {
      min-block-size: 2.75rem;
    }
  }
  @container goal-card (max-width: 33rem) {
    .check {
      margin-inline-start: 0;
      flex-basis: 100%;
    }
  }
</style>
