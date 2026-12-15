<script lang="ts">
  /**
   * How much guidance the person wants (tech affinity); its explanation stays
   * behind the info icon. A choice is never stored here: the host saves it.
   * Onboarding asks guidance alone; how much a new homelab sets up (setup
   * autonomy) is the stack default of the creation wizard's Goals step.
   */
  import {
    TECH_AFFINITIES,
    type SelfDisclosureTechAffinity,
  } from "#lib/api/operatorProfile.js";
  import InfoTip from "#lib/components/wizard/InfoTip.svelte";
  import { tr } from "#lib/i18n.svelte.js";

  interface Props {
    /** Distinguishes radio groups when two cards share a page. */
    name: string;
    techAffinity: SelfDisclosureTechAffinity | null;
    onTechAffinityChange: (value: SelfDisclosureTechAffinity) => void;
  }

  let { name, techAffinity, onTechAffinityChange }: Props = $props();
</script>

<div
  class="axes"
  data-testid="self-disclosure-axes"
>
  <fieldset class="axis" role="radiogroup">
    <legend>
      <span>{tr("wizard.selfDisclosure.question.techAffinity")}</span>
      <InfoTip
        topic={tr("wizard.selfDisclosure.question.techAffinity")}
        text={tr("wizard.selfDisclosure.techAffinity.info")}
      />
    </legend>
    <div class="options">
      {#each TECH_AFFINITIES as value (value)}
        <label
          class:selected={techAffinity === value}
          data-testid={`self-disclosure-tech-affinity-${value}`}
        >
          <input
            class="sr-only"
            type="radio"
            name={`${name}-tech-affinity`}
            {value}
            checked={techAffinity === value}
            onchange={() => onTechAffinityChange(value)}
          />
          <span class="dot" aria-hidden="true"><span></span></span>
          <span
            ><strong>{tr(`wizard.selfDisclosure.techAffinity.${value}`)}</strong
            ><small
              >{tr(`wizard.selfDisclosure.techAffinity.hint.${value}`)}</small
            ></span
          >
        </label>
      {/each}
    </div>
  </fieldset>
</div>

<style>
  .axes {
    display: grid;
    gap: 20px;
    max-width: 32rem;
  }
  .axis {
    min-width: 0;
    padding: 0;
    margin: 0;
    border: 0;
  }
  legend {
    display: flex;
    align-items: center;
    gap: 6px;
    margin-bottom: 10px;
    font-size: 13px;
    font-weight: 620;
  }
  .options {
    overflow: hidden;
    border: 1px solid var(--border);
    border-radius: 14px;
    background: var(--card);
  }
  label {
    position: relative;
    display: grid;
    grid-template-columns: 18px minmax(0, 1fr);
    gap: 12px;
    align-items: center;
    min-height: 62px;
    padding: 12px 16px;
    border-bottom: 1px solid var(--border);
    cursor: pointer;
    transition: background 150ms ease;
  }
  label:last-child {
    border-bottom: 0;
  }
  label:hover {
    background: color-mix(in oklch, var(--primary) 3%, var(--card));
  }
  label:focus-within {
    z-index: 1;
    outline: 2px solid var(--ring);
    outline-offset: -3px;
  }
  label.selected {
    background: color-mix(in oklch, var(--primary) 6%, var(--card));
  }
  .dot {
    width: 17px;
    height: 17px;
    padding: 4px;
    border: 1.5px solid var(--border);
    border-radius: 999px;
  }
  .selected .dot {
    border-color: var(--primary);
  }
  .selected .dot span {
    display: block;
    width: 100%;
    height: 100%;
    border-radius: inherit;
    background: var(--primary);
  }
  strong,
  small {
    display: block;
  }
  strong {
    font-size: 13px;
    font-weight: 620;
  }
  small {
    margin-top: 3px;
    color: var(--muted-foreground);
    font-size: 11px;
    line-height: 1.45;
  }
  @media (prefers-reduced-motion: reduce) {
    label {
      transition: none;
    }
  }
</style>
