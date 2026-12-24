<script lang="ts">
  /**
   * The in-place reconnection notice of the shared session renewal layer
   * (workspace AUTHENTICATION.md §6). Renewal never opens a window and never
   * asks a still-signed-in person to confirm: while it retries, this shows a
   * neutral "Reconnecting" status with a retry. The action stays pending and
   * nothing the person entered is lost. Only the Windows client without a
   * device sign-in asks for one: no retry could load anything there.
   */
  import {
    buildCloudAuthRedirectURL,
    V2_CLOUD_LOGIN_PATH,
  } from "#lib/auth/login-experience.js";
  import { sessionRenewal } from "#lib/auth/session-renewal.svelte.js";
  import { tr } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";

  const request = $derived(sessionRenewal.confirmation);

  let retrying = $state(false);

  async function retry() {
    if (request?.clientSignIn) {
      window.location.assign(buildCloudAuthRedirectURL(V2_CLOUD_LOGIN_PATH));
      return;
    }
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
        {request.clientSignIn
          ? tr("ui.login.signInWithKombifyCloud")
          : tr("ui.homelabDashboardPage.reconnecting")}
      </p>
      <Button
        type="button"
        variant={request.clientSignIn ? "primary" : "secondary"}
        testId="session-renewal-retry"
        disabled={retrying}
        onclick={retry}
      >
        {request.clientSignIn
          ? tr("ui.login.continueWithKombifyCloud")
          : tr("common.retry")}
      </Button>
    </div>
  </section>
{/if}
