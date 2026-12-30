<script lang="ts">
  import { Check } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import InfoTip from "../InfoTip.svelte";
  import SetupIllustration from "./SetupIllustration.svelte";

  // These are explicit actions with a separate, independently focusable
  // explanation. Reading the explanation must never apply a preset.
  let {
    id,
    title,
    help,
    chosen,
    disabled = false,
    recommended = false,
    testId,
    onclick,
  }: {
    id: string;
    title: string;
    help?: string;
    chosen: boolean;
    disabled?: boolean;
    recommended?: boolean;
    testId?: string;
    onclick: () => void;
  } = $props();
</script>

<div class="setup-preset">
  <button
    type="button"
    class="goal-template"
    aria-pressed={chosen}
    data-on={chosen || undefined}
    data-testid={testId}
    {disabled}
    {onclick}
  >
    <span class="drawing"><SetupIllustration {id} /></span>
    <strong>{title}</strong>
    {#if recommended}<span class="recommended"
        >{tr("wizard.templates.recommended")}</span
      >{/if}
    {#if chosen}<span class="selected"
        ><Check size={12} strokeWidth={3} aria-hidden="true" /></span
      >{/if}
  </button>
  {#if help}
    <InfoTip topic={title} text={help} placement="corner" />
  {/if}
</div>

<style>
  .setup-preset {
    position: relative;
    min-width: 0;
    --info-tip-top: 3px;
    --info-tip-end: 3px;
  }
  .goal-template {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: start;
    width: 100%;
    height: 100%;
    gap: 4px;
    padding: 8px;
    border-radius: var(--radius-control, 10px);
    border: 1px solid var(--border);
    font: inherit;
    text-align: center;
    color: var(--foreground);
    background: var(--card);
    cursor: pointer;
    overflow-wrap: anywhere;
    hyphens: auto;
  }
  .goal-template:hover:enabled {
    border-color: color-mix(in oklab, var(--primary) 60%, var(--border));
    background: color-mix(in oklab, var(--primary) 4%, var(--card));
  }
  .goal-template[data-on] {
    border-color: var(--primary);
    background: color-mix(in oklab, var(--primary) 7%, var(--card));
    box-shadow: inset 0 0 0 0.5px var(--primary);
  }
  .goal-template:disabled {
    cursor: not-allowed;
    opacity: 0.6;
  }
  .goal-template:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  .drawing {
    width: min(100% - 44px, clamp(54px, 11cqi, 72px));
    flex: none;
  }
  strong {
    min-width: 0;
    max-width: 100%;
    font-size: 0.875rem;
    line-height: 1.3;
    font-weight: 650;
  }
  .recommended {
    padding: 1px 5px;
    border-radius: 999px;
    font-size: 0.6875rem;
    font-weight: 650;
    line-height: 1.4;
    color: var(--primary-ink);
    background: color-mix(in oklab, var(--primary) 13%, transparent);
  }
  .selected {
    position: absolute;
    inset-block-start: 8px;
    inset-inline-start: 8px;
    display: grid;
    place-items: center;
    width: 17px;
    height: 17px;
    border-radius: 50%;
    color: var(--primary-foreground);
    background: var(--primary);
  }
  @container goal-card (max-width: 29.99rem) {
    .goal-template {
      flex-flow: row wrap;
      justify-content: start;
      gap: 4px 8px;
      padding-inline: 8px 40px;
      text-align: start;
    }
    .drawing {
      width: 48px;
    }
    strong {
      flex: 1 1 6rem;
    }
    .selected {
      inset-inline-start: 4px;
      inset-block-start: 4px;
    }
  }
  @media (pointer: coarse) {
    .setup-preset :global(.info-trigger) {
      width: 44px;
      height: 44px;
    }
    .goal-template {
      min-height: 52px;
    }
    @container goal-card (max-width: 29.99rem) {
      .goal-template {
        padding-inline-end: 50px;
      }
    }
  }
  @media (forced-colors: active) {
    .selected {
      color: HighlightText;
      background: Highlight;
      forced-color-adjust: none;
    }
    .goal-template[data-on] {
      border-color: Highlight;
    }
  }
</style>
