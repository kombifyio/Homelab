<script lang="ts">
  import { goto } from "$app/navigation";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { creationHref } from "#lib/server-links.js";
  import { SettingsRow, SettingsSection } from "@kombiverselabs/ui/settings";
  import { Plus, Server } from "@lucide/svelte";
</script>

<!-- The first screen of an empty homelab: the two real ways to start,
     each opening the creation wizard in its mode. -->
<div class="max-w-3xl" data-testid="homelab-start">
  <SettingsSection
    id="homelab-start"
    title={tr("ui.homelab.start")}
    lead={tr("ui.homelab.startLead")}
  >
    <SettingsRow
      label={tr("ui.homelab.startConnect")}
      description={tr("ui.homelab.startConnectHint")}
    >
      <Button
        variant="primary"
        testId="homelab-start-connect"
        anchor="homelab-wizard-entry"
        onclick={() => goto(creationHref("start"))}
      >
        <Server class="h-4 w-4" />
        {tr("ui.homelab.startConnectAction")}
      </Button>
    </SettingsRow>
    <SettingsRow
      label={tr("ui.homelab.startNew")}
      description={tr("ui.homelab.startNewHint")}
    >
      <Button
        variant="secondary"
        testId="homelab-start-new"
        onclick={() => goto(creationHref("start-new-server"))}
      >
        <Plus class="h-4 w-4" />
        {tr("ui.homelab.startNewAction")}
      </Button>
    </SettingsRow>
  </SettingsSection>
</div>
