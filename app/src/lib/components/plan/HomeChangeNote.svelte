<!--
  The one short hint beside a change of a running homelab that this account
  cannot make: without a plan it leads to the plans, which open beside this page
  so that nothing typed here is lost, and the page reads the rights again when
  the person comes back. A household member reads that the owner decides. Shows
  nothing while nothing stands in the way, and never on a self-hosted Homelab.
-->
<script lang="ts">
  import { cn } from "#lib/utils.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { homeChangesRefused } from "#lib/stores/features.js";
  import { homeChangeText, planHref, rereadPlan } from "#lib/support/plan.js";

  let {
    class: className = "",
    planText,
  }: {
    class?: string;
    /** Says more than the short hint, where a free way stands beside it. */
    planText?: string;
  } = $props();

  // Only a person who went to the plans can come back from them.
  let left = false;
  function returned() {
    if (!left || document.visibilityState !== "visible") return;
    left = false;
    void rereadPlan();
  }
</script>

<svelte:window onfocus={returned} />

{#if $homeChangesRefused}
  <p
    role="note"
    class={cn("text-sm text-muted-foreground", className)}
    data-testid="home-change-note"
    data-reason={$homeChangesRefused}
  >
    {$homeChangesRefused === "plan_required" && planText
      ? planText
      : homeChangeText($homeChangesRefused)}
    {#if $homeChangesRefused === "plan_required"}
      <a
        class="font-medium whitespace-nowrap text-primary underline-offset-4 hover:underline"
        href={planHref()}
        target="_blank"
        rel="noopener"
        onclick={() => (left = true)}>{tr("maintenance.choosePlan")}</a
      >
    {/if}
  </p>
{/if}
