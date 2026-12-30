<script lang="ts">
  import { ArrowRight, Check } from "@lucide/svelte";
  import NodePathIllustration from "../NodePathIllustration.svelte";
  import InfoTip from "../InfoTip.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    SOURCE_TIPS,
    type ProvisioningBranch,
    type ProvisioningChoice,
  } from "./provisioning-helpers.js";

  let {
    branch,
    choices,
    shopping,
    selectedEntry,
    planNeeded,
    managedRuntimeSelectable,
    canEditManaged,
    managedReturnPending,
    managedSummary,
    onChooseMode,
  }: {
    branch: ProvisioningBranch;
    choices: readonly ProvisioningChoice[];
    shopping: boolean;
    selectedEntry: string;
    planNeeded: boolean;
    managedRuntimeSelectable: boolean;
    canEditManaged: boolean;
    managedReturnPending: boolean;
    managedSummary: string;
    onChooseMode: (mode: string) => void;
  } = $props();
</script>

{#key branch}
  <div class="source-options">
    {#each choices as mode (mode.value)}
      {@const selected = shopping
        ? mode.value === "partner"
        : (mode.value === "kombify-cloud" && planNeeded) ||
          selectedEntry === mode.value}
      {@const unavailable =
        mode.value === "kombify-cloud" && !managedRuntimeSelectable}
      {@const tip = SOURCE_TIPS[mode.value]}
      <div class="source-slot">
        <button
          type="button"
          class="source-card"
          class:selected
          aria-pressed={selected}
          aria-describedby={unavailable
            ? "managed-runtime-availability"
            : undefined}
          disabled={unavailable &&
            !canEditManaged &&
            (!planNeeded || managedReturnPending)}
          data-testid={mode.testId}
          onclick={() => onChooseMode(mode.value)}
        >
          <span class="option-copy"
            ><span class="card-title">{tr(mode.titleKey)}</span><span
              class="card-copy">{tr(mode.descriptionKey)}</span
            ></span
          >
          <span class="option-art"
            ><NodePathIllustration kind={mode.value} /></span
          >
          <span class="card-action">
            {#if unavailable}<span>{managedSummary}</span>
            {:else if selected}<span
                ><Check size={15} aria-hidden="true" />{tr(
                  "wizard.server.choice.selected",
                )}</span
              >
            {:else}<span
                >{tr(
                  mode.value === "partner"
                    ? "wizard.server.partner.explore"
                    : "wizard.server.choice.choose",
                )}<ArrowRight
                  size={15}
                  class="rtl:rotate-180"
                  aria-hidden="true"
                /></span
              >{/if}
          </span>
        </button>
        {#if tip}<InfoTip
            topic={tr(mode.titleKey)}
            text={tr(tip.text)}
            docs={tip.docs}
            placement="corner"
          />{/if}
      </div>
    {/each}
  </div>
{/key}

<style>
  .source-slot {
    position: relative;
    display: grid;
  }
  .source-options {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 24px;
    animation: choices-in 200ms ease-out;
  }
  .source-card {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(115px, 30%);
    grid-template-rows: 1fr auto;
    align-items: center;
    column-gap: 18px;
    text-align: start;
    padding: 22px 26px 18px;
    border: 1px solid var(--border);
    border-radius: var(--radius-panel, 18px);
    background: var(--card);
    min-height: 210px;
    overflow: hidden;
    cursor: pointer;
    transition:
      border-color 180ms,
      background 180ms,
      transform 180ms;
  }
  .source-card:hover:not(:disabled) {
    transform: translateY(-2px);
    border-color: color-mix(in oklch, var(--primary) 65%, var(--border));
  }
  .source-card.selected {
    border-color: var(--primary);
    background: color-mix(in oklch, var(--primary) 5%, var(--card));
  }
  .source-card:disabled {
    cursor: not-allowed;
    color: var(--muted-foreground);
  }
  .source-card:disabled .option-art {
    opacity: 0.45;
  }
  .option-copy {
    display: grid;
    gap: 12px;
  }
  .card-title {
    font-size: clamp(19px, 2cqi, 25px);
    font-weight: 550;
    letter-spacing: -0.025em;
    line-height: 1.2;
    text-wrap: balance;
  }
  .card-copy {
    color: var(--muted-foreground);
    font-size: 13px;
    line-height: 1.75;
    max-width: 37ch;
  }
  .option-art {
    display: block;
    margin-inline-end: -6px;
  }
  .card-action {
    grid-column: 1 / -1;
    padding-top: 20px;
    font-size: 12px;
    color: var(--primary);
  }
  .card-action > span {
    display: inline-flex;
    gap: 8px;
    align-items: center;
  }
  .source-card:disabled .card-action {
    color: var(--muted-foreground);
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 5px;
  }
  @keyframes choices-in {
    from {
      opacity: 0;
      transform: translateY(5px);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .source-options {
      animation: none;
    }
    button {
      transition: none;
    }
    .source-card:hover:not(:disabled) {
      transform: none;
    }
  }
  @container node-sources (max-width: 700px) {
    .source-card {
      padding: 18px;
      grid-template-columns: 1fr;
    }
    .option-art {
      grid-row: 1;
      width: 150px;
      margin: auto;
    }
  }
  @container node-sources (max-width: 420px) {
    .source-options {
      grid-template-columns: 1fr;
      gap: 14px;
    }
    .source-card {
      grid-template-columns: 1fr 90px;
      min-height: 185px;
    }
    .option-art {
      grid-row: auto;
      width: 100%;
    }
  }
</style>
