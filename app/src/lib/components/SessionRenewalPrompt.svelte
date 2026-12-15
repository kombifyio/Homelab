<script lang="ts">
  /**
   * The in-place reconnection notice of the shared session renewal layer
   * (workspace AUTHENTICATION.md §6). Renewal never opens a window and never
   * asks a still-signed-in person to confirm: while it retries, this shows a
   * neutral "Reconnecting" status with a retry. The action stays pending and
   * nothing the person entered is lost.
   */
  import { sessionRenewal } from "#lib/auth/session-renewal.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";

  const request = $derived(sessionRenewal.confirmation);

  let retrying = $state(false);

  async function retry() {
    retrying = true;
    try {
      await sessionRenewal.confirm().catch(() => undefined);
    } finally {
      retrying = false;
    }
  }
</script>

{#if request}
  <section
    class="mx-auto w-full max-w-7xl px-4 pt-4 sm:px-6"
    role="status"
    aria-live="polite"
    data-testid="session-renewal-prompt"
  >
    <div
      class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-card p-4 shadow-sm"
    >
      <p class="text-sm font-medium text-foreground">
        {tr("ui.homelabDashboardPage.reconnecting")}
      </p>
      <Button
        type="button"
        variant="secondary"
        testId="session-renewal-retry"
        disabled={retrying}
        onclick={retry}
      >
        {tr("common.retry")}
      </Button>
    </div>
  </section>
{/if}
