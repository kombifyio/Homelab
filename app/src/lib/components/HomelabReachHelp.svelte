<script lang="ts">
  // What a person can do when their server gets no connection back to a
  // Homelab that runs on this computer. Its servers connect to the computer
  // itself, so the network and Windows' own question decide. Homelab never
  // changes the firewall on its own.
  import { tr } from "#lib/i18n.svelte.js";

  let { titled = true }: { titled?: boolean } = $props();
</script>

<div class="space-y-2 text-sm text-muted-foreground" data-testid="homelab-reach-help">
  {#if titled}
    <p class="font-medium text-foreground">{tr("connect.reach.title")}</p>
  {/if}
  <ul class="list-disc space-y-1.5 ps-5">
    <li>{tr("connect.reach.sameNetwork")}</li>
    <li>{tr("connect.reach.windows")}</li>
    <li>
      {tr("connect.reach.rented")}
      <a
        href="/client/onboarding?client=windows"
        class="text-primary underline underline-offset-2"
        >{tr("connect.reach.withAccount")}</a
      >
    </li>
  </ul>
</div>
