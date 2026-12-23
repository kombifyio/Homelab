<script lang="ts">
  import { Fingerprint, LifeBuoy } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";

  // The chosen route describes intent only. IdentitySetup below gets the
  // actual origin from the Authority and owns the passkey action.
  let {
    route,
    planning = false,
  }: {
    route: "managed" | "home" | "anywhere" | "existing";
    planning?: boolean;
  } = $props();
</script>

<section class="my-4 flex gap-3 text-sm" data-testid="owner-access-guide">
  <Fingerprint class="mt-0.5 size-5 shrink-0 text-primary" aria-hidden="true" />
  <div class="grid min-w-0 max-w-prose gap-1.5">
    <h3 class="font-semibold text-foreground">
      {tr("wizard.ownerAccess.address")}
    </h3>
    <p class="leading-relaxed text-muted-foreground">
      {tr(`wizard.ownerAccess.${route}`)}
      {tr("wizard.ownerAccess.change")}
    </p>
    {#if !planning}
      <details class="mt-2 border-t border-border pt-3">
        <summary class="cursor-pointer font-medium text-primary">
          <LifeBuoy class="mx-1 inline size-4" aria-hidden="true" />
          {tr("wizard.ownerAccess.help")}
        </summary>
        <div class="mt-3 grid gap-2 leading-relaxed text-muted-foreground">
          <p>{tr("wizard.ownerAccess.spare")}</p>
          <p>{tr("wizard.ownerAccess.console")}</p>
          <p>{tr("wizard.ownerAccess.device")}</p>
          <p>{tr("wizard.ownerAccess.backup")}</p>
        </div>
      </details>
    {/if}
  </div>
</section>
