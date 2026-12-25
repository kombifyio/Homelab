<!-- The home is ready, but its owner has no passkey yet: the one step still missing. -->
<script lang="ts">
  import { Fingerprint } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";

  let { href }: { href: string } = $props();
</script>

<section
  class="flex flex-wrap items-center gap-x-4 gap-y-3 rounded-xl border border-border bg-background p-4"
  aria-labelledby="passkey-missing-title"
  data-testid="dashboard-passkey-missing"
>
  <Fingerprint class="size-5 shrink-0 text-primary" aria-hidden="true" />
  <div class="min-w-0 flex-1 basis-56">
    <h2
      id="passkey-missing-title"
      class="text-sm font-semibold text-foreground"
    >
      {tr("dashboard.passkeyMissing.title")}
    </h2>
    <p class="mt-1 text-sm text-muted-foreground">
      {tr("dashboard.passkeyMissing.body")}
    </p>
  </div>
  <a
    {href}
    data-kx="control"
    data-variant="primary"
    class="inline-flex min-h-11 items-center justify-center rounded-lg px-4 py-2 text-sm font-medium"
    >{tr("wizard.identity.activate")}</a
  >
</section>
