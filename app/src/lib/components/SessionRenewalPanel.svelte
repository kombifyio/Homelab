<script lang="ts">
  /**
   * Shown where a page's action waits on session renewal (workspace
   * AUTHENTICATION.md §6). Neutral: the action is pending and nothing is wrong
   * with the account. "Try again" renews in place without opening a window and
   * then runs the page's action again.
   */
  import { sessionRenewal } from "#lib/auth/session-renewal.svelte.js";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";

  interface Props {
    /** Optional message id for a body line under the status. */
    bodyKey?: MessageKey;
    /** Runs the page's action again once the session is renewed. */
    onRenewed?: () => void | Promise<void>;
  }

  const { bodyKey, onRenewed }: Props = $props();

  let renewing = $state(false);

  async function retry() {
    renewing = true;
    try {
      const renewed = await sessionRenewal.renewWithGesture().catch(() => false);
      if (renewed) await onRenewed?.();
    } finally {
      renewing = false;
    }
  }
</script>

<!-- Self-hides while the shared reconnection notice is visible so notices never stack. -->
{#if !sessionRenewal.confirmation}
  <div
    class="rounded-lg border border-border bg-card p-4 text-sm text-foreground"
    role="status"
    aria-live="polite"
    data-testid="session-renewal-panel"
  >
    <p class="font-medium">{tr("ui.homelabDashboardPage.reconnecting")}</p>
    {#if bodyKey}
      <p class="mt-1 text-muted-foreground">{tr(bodyKey)}</p>
    {/if}
    <div class="mt-3 flex flex-wrap gap-2">
      <Button
        variant="secondary"
        testId="session-renewal-retry-action"
        disabled={renewing}
        onclick={retry}
      >
        {tr("common.retry")}
      </Button>
    </div>
  </div>
{/if}
