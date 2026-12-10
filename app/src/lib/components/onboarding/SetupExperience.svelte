<script lang="ts">
  /**
   * The guidance half of the person's profile in the first-visit setup: how
   * much guidance Homelab shows (tech affinity). It changes nothing on a
   * server, so onboarding owns it; setup depth (setup autonomy) decides what
   * runs and is asked by the creation wizard. "Later" stores nothing.
   */
  import type { SelfDisclosureTechAffinity } from "#lib/api/operatorProfile.js";
  import { tr } from "#lib/i18n.svelte.js";
  import SelfDisclosureAxes from "./SelfDisclosureAxes.svelte";
  import "../wizard/substep-rail.css";

  interface Props {
    /** The place of this page in the setup, for the sub-step markers. */
    position: number;
    techAffinity: SelfDisclosureTechAffinity | null;
    onTechAffinityChange: (value: SelfDisclosureTechAffinity) => void;
  }

  let { position, techAffinity, onTechAffinityChange }: Props = $props();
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

  <div data-substep>
    <SelfDisclosureAxes
      name="setup-profile"
      {techAffinity}
      {onTechAffinityChange}
    />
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
  .note {
    margin-top: 12px;
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.6;
  }
</style>
