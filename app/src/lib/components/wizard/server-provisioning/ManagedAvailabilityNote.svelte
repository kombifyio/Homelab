<script lang="ts">
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import type { CreationContext } from "#lib/creation/context.js";
  import { tr } from "#lib/i18n.svelte.js";

  let {
    planNeeded,
    managedPlan,
    managedUnavailableReason,
    verificationFailed,
    featuresReady,
    featuresLoading,
    allowancePending,
    onRecheck,
    onSelectOwned,
  }: {
    planNeeded: boolean;
    managedPlan: CreationContext["managedPlan"];
    managedUnavailableReason: string;
    verificationFailed: boolean;
    featuresReady: boolean;
    featuresLoading: boolean;
    allowancePending: boolean;
    onRecheck: () => void;
    onSelectOwned: () => void;
  } = $props();
</script>

<div
  class="availability-note"
  id="managed-runtime-availability"
  tabindex="-1"
  role="status"
  data-testid="managed-runtime-unavailable"
  data-plan-needed={planNeeded ? "" : undefined}
>
  {#if planNeeded && managedPlan}
    <!-- No plan yet: the plan page (its checkout returns here), or the
         free way with a device of one's own. -->
    <p>
      {tr(
        managedPlan.returned
          ? "wizard.server.managed.planActivating"
          : "wizard.server.managed.planNeeded",
      )}
    </p>
    {#if managedPlan.returned}<button
        type="button"
        onclick={onRecheck}
        data-testid="retry-entitlement-check"
        >{tr("wizard.server.managed.retry")}</button
      >{:else}<LinkButton
        variant="primary"
        size="sm"
        href={managedPlan.href}
        target="_top"
        >{tr("maintenance.choosePlan")}</LinkButton
      >{/if}
    <button
      type="button"
      onclick={onSelectOwned}
      data-testid="managed-plan-own-device"
      >{tr("wizard.server.managed.ownDeviceFree")}</button
    >
  {:else}
    <p>{managedUnavailableReason}</p>
    {#if verificationFailed}<button
        type="button"
        onclick={onRecheck}
        disabled={featuresLoading}
        data-testid="retry-entitlement-check"
        >{tr("wizard.server.managed.retry")}</button
      >{/if}
    {#if featuresReady && !featuresLoading && !allowancePending}<button
        type="button"
        onclick={onSelectOwned}
        data-testid="managed-plan-own-device"
        >{tr("wizard.server.managed.ownDeviceFree")}</button
      >{/if}
  {/if}
</div>

<style>
  .availability-note {
    margin-top: 17px;
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 6px 16px;
    font-size: 12px;
    line-height: 1.7;
    color: var(--muted-foreground);
  }
  .availability-note p {
    max-width: 110ch;
  }
  .availability-note button {
    color: var(--primary);
    text-decoration: underline;
    cursor: pointer;
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 5px;
  }
  @media (prefers-reduced-motion: reduce) {
    button {
      transition: none;
    }
  }
</style>
