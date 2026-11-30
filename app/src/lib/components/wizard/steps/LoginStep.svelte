<script lang="ts">
  import type { WizardDeploymentLane } from "#lib/wizard/index.js";
  import type { OwnerSlice } from "#lib/creation/core/index.js";
  import type { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import OwnerSourceSelector from "../owner/OwnerSourceSelector.svelte";
  import PasskeySetupSection from "../owner/PasskeySetupSection.svelte";
  let {
    config,
    owner,
    lane,
  }: {
    config: OwnerSlice;
    owner: OwnerStepState;
    lane: WizardDeploymentLane;
  } = $props();
</script>

<div class="login-step" data-testid="easy-step-5">
  <header class="login-heading">
    <p class="eyebrow">{tr("wizard.login.setup.eyebrow")}</p>
    <h2>{tr("wizard.login.setup.title")}</h2>
    <p class="intro">{tr("wizard.login.setup.subtitle")}</p>
  </header>
  <OwnerSourceSelector {config} {owner} {lane} />
  {#if !owner.bootstrapSkipped}
    <PasskeySetupSection {config} {owner} />
  {/if}
</div>

<style>
  .login-step {
    display: grid;
    gap: 28px;
  }
  .login-heading {
    padding-block: 14px 10px;
  }
  .eyebrow {
    color: var(--primary);
    font-size: 10px;
    font-weight: 650;
    text-transform: uppercase;
    letter-spacing: 0.12em;
    margin-bottom: 9px;
  }
  h2 {
    font-size: clamp(27px, 3vw, 36px);
    font-weight: 600;
    line-height: 1.15;
    letter-spacing: -0.035em;
    margin-bottom: 13px;
  }
  .intro {
    max-width: 760px;
    color: var(--muted-foreground);
    font-size: 15px;
    line-height: 1.8;
  }
</style>
