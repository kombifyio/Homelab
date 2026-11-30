<script lang="ts">
  /**
   * How hands-on the person wants to be: the five levels the self-description
   * and the account profile already know, one choice, in the radio list of the
   * Users step. It sets how many questions a use case asks and whether its
   * explanations start open; it never limits what can be done.
   */
  import type { SelfDisclosureExperience } from "#lib/api/operatorProfile.js";
  import { tr } from "#lib/i18n.svelte.js";
  import "../wizard/substep-rail.css";

  interface Props {
    /** The place of this page in the setup, for the sub-step markers. */
    position: number;
    value: SelfDisclosureExperience;
    onChange: (value: SelfDisclosureExperience) => void;
  }

  let { position, value, onChange }: Props = $props();

  const levels: readonly SelfDisclosureExperience[] = [
    "hands-off",
    "guided",
    "curious",
    "techie",
    "expert",
  ];
</script>

<div
  class="step substep-flow"
  style:--substep-prefix={`"${position}."`}
  data-testid="setup-experience"
>
  <header class="heading">
    <p class="eyebrow">{tr("setup.experience.eyebrow")}</p>
    <h1>{tr("setup.experience.heading")}</h1>
    <p class="intro">{tr("setup.experience.intro")}</p>
  </header>

  <div class="levels-block" data-substep>
    <fieldset class="levels" role="radiogroup">
      <legend class="sr-only">{tr("setup.experience.heading")}</legend>
      {#each levels as level (level)}
        <label
          class:selected={value === level}
          data-testid={`setup-experience-${level}`}
        >
          <input
            class="sr-only"
            type="radio"
            name="setup-experience"
            value={level}
            checked={value === level}
            onchange={() => onChange(level)}
          />
          <span class="level-dot" aria-hidden="true"><span></span></span>
          <span
            ><strong>{tr(`wizard.selfDisclosure.experience.${level}`)}</strong
            ><small>{tr(`setup.experience.hint.${level}`)}</small></span
          >
        </label>
      {/each}
    </fieldset>
    <p class="note">{tr("setup.experience.note")}</p>
  </div>
</div>

<style>
  .step {
    display: grid;
    gap: 32px;
  }
  .heading {
    padding-block: 14px 2px;
  }
  .eyebrow {
    margin-bottom: 9px;
    color: var(--primary);
    font-size: 10px;
    font-weight: 650;
    letter-spacing: 0.12em;
    text-transform: uppercase;
  }
  h1 {
    font-size: clamp(27px, 3vw, 36px);
    font-weight: 600;
    letter-spacing: -0.035em;
    line-height: 1.15;
    text-wrap: balance;
  }
  .intro {
    max-width: 65ch;
    margin-top: 14px;
    color: var(--muted-foreground);
    font-size: 14px;
    line-height: 1.75;
  }
  .levels {
    display: grid;
    gap: 0;
    padding: 0;
    margin: 0;
    overflow: hidden;
    border: 1px solid var(--border);
    border-radius: 14px;
    background: var(--card);
  }
  .levels label {
    position: relative;
    display: grid;
    grid-template-columns: 18px minmax(0, 1fr);
    gap: 12px;
    align-items: center;
    min-height: 70px;
    padding: 13px 18px;
    border-bottom: 1px solid var(--border);
    cursor: pointer;
    transition: background 150ms ease;
  }
  .levels label:last-child {
    border-bottom: 0;
  }
  .levels label:hover {
    background: color-mix(in oklch, var(--primary) 3%, var(--card));
  }
  .levels label:focus-within {
    z-index: 1;
    outline: 2px solid var(--ring);
    outline-offset: -3px;
  }
  .levels label.selected {
    background: color-mix(in oklch, var(--primary) 6%, var(--card));
  }
  .level-dot {
    width: 17px;
    height: 17px;
    padding: 4px;
    border: 1.5px solid var(--border);
    border-radius: 999px;
  }
  .selected .level-dot {
    border-color: var(--primary);
  }
  .selected .level-dot span {
    display: block;
    width: 100%;
    height: 100%;
    border-radius: inherit;
    background: var(--primary);
  }
  .levels strong,
  .levels small {
    display: block;
  }
  .levels strong {
    font-size: 13px;
    font-weight: 620;
  }
  .levels small {
    margin-top: 3px;
    color: var(--muted-foreground);
    font-size: 11px;
    line-height: 1.45;
  }
  .note {
    margin-top: 12px;
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.6;
  }
</style>
