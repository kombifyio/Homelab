<script lang="ts">
  /**
   * The way to the person's rooms. The household in Cloud knows whether a Home
   * Assistant is connected and whether a room list arrived. Homelab does not, so
   * this says nothing about the installation it stands beside.
   */
  import { cloudHref } from "#lib/cloud-links.js";
  import { tr } from "#lib/i18n.svelte.js";
</script>

<div class="space-y-1 text-sm" data-testid="household-rooms">
  <p class="text-muted-foreground">
    {tr("ui.services.adoptedAccess.roomsHint")}
  </p>
  <a
    class="inline-block font-medium underline underline-offset-4"
    href={cloudHref("/dashboard/household?tab=setup&assign")}
    target="_blank"
    rel="noopener noreferrer">{tr("ui.services.adoptedAccess.rooms")}</a
  >
</div>
