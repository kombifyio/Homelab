<script lang="ts">
  /** Takes the approval of a first setup back while nothing was sent yet. */
  import {
    firstSetup,
    withdrawFirstSetup,
  } from "#lib/adoption/first-setup.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { creation } from "./creation-controller.svelte.js";

  let busy = $state(false);
  let message = $state("");
  const approved = $derived(
    firstSetup.started?.jobId === creation.jobId ? firstSetup.started : null,
  );

  async function withdraw() {
    if (!approved) return;
    busy = true;
    message = "";
    try {
      await withdrawFirstSetup(approved.stackId, approved.jobId);
      message = tr("firstSetup.reason.approvalWithdrawn");
    } catch (cause) {
      message = cause instanceof Error ? cause.message : String(cause);
    } finally {
      busy = false;
    }
  }
</script>

{#if approved || message}
  <section
    class="flex flex-wrap items-center gap-3 rounded-2xl border border-border p-4 text-sm"
    data-testid="first-setup-withdrawal"
  >
    <p class="min-w-0 flex-1" role="status">
      {message || tr("firstSetup.checkingAccess")}
    </p>
    {#if approved}
      <Button onclick={withdraw} disabled={busy} testId="first-setup-withdraw"
        >{tr("ui.services.adoptionConsent.withdraw")}</Button
      >
    {/if}
  </section>
{/if}
