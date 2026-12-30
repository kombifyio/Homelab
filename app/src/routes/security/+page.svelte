<script lang="ts">
  // Default off (platform-d298i3). Never mount the overview or request
  // advisories until the feature is enabled.
  import { Button } from "@kombiverselabs/ui/primitives";
  import FeatureGate from "#lib/components/FeatureGate.svelte";
  import SecurityOverview from "#lib/components/security/SecurityOverview.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { START_PAGE_HREF } from "#lib/navigation.js";
  import { isSaaSEmbedded } from "#lib/stores/deploymentMode.js";
  import { features, SECURITY_ADVISORIES_FLAG } from "#lib/stores/features.js";

  const { ready, error } = features;
</script>

<FeatureGate feature={SECURITY_ADVISORIES_FLAG} showDisabledHint={false}>
  <SecurityOverview />
  {#snippet fallback()}
    {#if $isSaaSEmbedded}
      <section class="mx-auto flex max-w-lg flex-col items-center gap-4 p-6 text-center">
        {#if !$ready && !$error}
          <LoadingNote label={tr("common.loading")} />
        {:else}
          <p role="status">
            {tr("nav.security")} · {tr("state.unavailable")}
          </p>
        {/if}
        <Button variant="secondary" href={START_PAGE_HREF}>
          {tr("ui.errorPage.home")}
        </Button>
      </section>
    {/if}
  {/snippet}
</FeatureGate>
