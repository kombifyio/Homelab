<script lang="ts">
  /**
   * The paired two-axis profile card: how much guidance the person wants
   * (tech affinity) beside how much a new homelab sets up for them (setup
   * autonomy). The axes are independent; each decides only what it names, and
   * their explanations stay behind the info icons. A choice is never stored
   * here: the host saves it, and its skip stores nothing. Without
   * `onSetupAutonomyChange` only the guidance axis renders: onboarding asks
   * guidance alone, setup depth belongs to the creation wizard.
   */
  import {
    SETUP_AUTONOMIES,
    TECH_AFFINITIES,
    type SelfDisclosureSetupAutonomy,
    type SelfDisclosureTechAffinity,
  } from "#lib/api/operatorProfile.js";
  import InfoTip from "#lib/components/wizard/InfoTip.svelte";
  import { tr } from "#lib/i18n.svelte.js";

  interface Props {
    /** Distinguishes radio groups when two cards share a page. */
    name: string;
    techAffinity: SelfDisclosureTechAffinity | null;
    setupAutonomy?: SelfDisclosureSetupAutonomy | null;
    onTechAffinityChange: (value: SelfDisclosureTechAffinity) => void;
    onSetupAutonomyChange?: (value: SelfDisclosureSetupAutonomy) => void;
  }

  let {
    name,
    techAffinity,
    setupAutonomy = null,
    onTechAffinityChange,
    onSetupAutonomyChange,
  }: Props = $props();
</script>

<div
  class="axes"
  class:single={!onSetupAutonomyChange}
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

  {#if onSetupAutonomyChange}
  <fieldset class="axis" role="radiogroup">
    <legend>
      <span>{tr("wizard.selfDisclosure.question.setupAutonomy")}</span>
      <InfoTip
        topic={tr("wizard.selfDisclosure.question.setupAutonomy")}
        text={tr("wizard.selfDisclosure.setupAutonomy.info")}
      />
    </legend>
    <div class="options">
      {#each SETUP_AUTONOMIES as value (value)}
        <label
          class:selected={setupAutonomy === value}
          data-testid={`self-disclosure-setup-autonomy-${value}`}
        >
          <input
            class="sr-only"
            type="radio"
            name={`${name}-setup-autonomy`}
            {value}
            checked={setupAutonomy === value}
            onchange={() => onSetupAutonomyChange?.(value)}
          />
          <span class="dot" aria-hidden="true"><span></span></span>
          <span
            ><strong
              >{tr(`wizard.selfDisclosure.setupAutonomy.${value}`)}</strong
            ><small
              >{tr(`wizard.selfDisclosure.setupAutonomy.hint.${value}`)}</small
            ></span
          >
        </label>
      {/each}
    </div>
    {#if setupAutonomy === "manual"}
      <p class="note" data-testid="self-disclosure-manual-note">
        {tr("wizard.selfDisclosure.setupAutonomy.manualNote")}
      </p>
    {/if}
  </fieldset>
  {/if}
</div>

<style>
  .axes {
    display: grid;
    gap: 20px;
  }
  @media (min-width: 760px) {
    .axes:not(.single) {
      grid-template-columns: repeat(2, minmax(0, 1fr));
      align-items: start;
    }
  }
  .axes.single {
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
  .note {
    margin-top: 10px;
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.6;
  }
  @media (prefers-reduced-motion: reduce) {
    label {
      transition: none;
    }
  }
</style>
