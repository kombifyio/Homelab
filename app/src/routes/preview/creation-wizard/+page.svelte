<script lang="ts">
  import { page } from "$app/state";
  import CreationWizardPreview from "#lib/components/wizard/CreationWizardPreview.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import OwnerAccessGuide from "#lib/components/wizard/owner/OwnerAccessGuide.svelte";

  const ownerAccess = $derived(page.url.searchParams.get("ownerAccess"));
</script>

<svelte:head>
  <title>{tr("wizard.preview.label")} | Homelab Runtime</title>
  <meta name="robots" content="noindex, nofollow" />
</svelte:head>

{#if ownerAccess === "managed" || ownerAccess === "home" || ownerAccess === "anywhere" || ownerAccess === "existing"}
  <div class="mx-auto max-w-3xl p-5 sm:p-10">
    <h2 class="text-xl font-semibold">{tr("wizard.settings.loginTitle")}</h2>
    <OwnerAccessGuide route={ownerAccess} />
  </div>
{:else}
  <CreationWizardPreview
    catalogTag={page.url.searchParams.get("catalog") ?? "latest"}
    look={page.url.searchParams.get("look") ?? ""}
  />
{/if}
