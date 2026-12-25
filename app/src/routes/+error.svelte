<script lang="ts">
  import { page } from "$app/state";
  import { Button } from "@kombiverselabs/ui/primitives";
  import { tr } from "#lib/i18n.svelte.js";

  const missing = $derived(page.status === 404 || page.status === 410);
  const title = $derived(
    missing
      ? tr("ui.errorPage.notFoundTitle")
      : tr("ui.errorPage.failedTitle"),
  );
</script>

<svelte:head>
  <title>{title} – Homelab Runtime</title>
</svelte:head>

<section
  class="mx-auto flex min-h-[60vh] max-w-lg flex-col items-center justify-center gap-4 p-6 text-center"
  data-testid="error-page"
>
  <h1 class="text-2xl font-semibold text-foreground">{title}</h1>
  <p class="text-sm text-muted-foreground" role="status">
    {missing
      ? tr("ui.errorPage.notFoundBody")
      : tr("ui.errorPage.failedBody")}
  </p>
  <div class="flex flex-wrap items-center justify-center gap-3">
    {#if !missing}
      <Button variant="secondary" onclick={() => window.location.reload()}>
        {tr("common.retry")}
      </Button>
    {/if}
    <Button variant="secondary" href="/dashboard">
      {tr("ui.errorPage.home")}
    </Button>
  </div>
  <p class="text-xs text-muted-foreground"><code>{page.status}</code></p>
</section>
