<script lang="ts">
  /**
   * Settings: connect your own AI agent over MCP (blueprint §3.2). The section
   * shows where an agent connects for how this Homelab runs (`mcp-connect.ts`)
   * and three starter prompts. It is only a guide: it connects nothing,
   * creates no external-agent profile before the client's own sign-in and
   * never changes the account's AI use choice, so it sits beside every choice.
   * In Full Local it names only the local ways in and claims no cloud path.
   */
  import { onMount } from "svelte";
  import { Check, Copy } from "@lucide/svelte";
  import { SettingsRow, SettingsSection } from "@kombiverselabs/ui/settings";
  import { getCloudLinkStatus } from "#lib/api/cloudlink.js";
  import Button from "#lib/components/ui/Button.svelte";
  import {
    dataProfileState,
    loadDataProfile,
  } from "#lib/data-profile/data-profile.js";
  import type { MessageKey } from "#lib/i18n.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    CLOUD_MCP_ADDRESS,
    HOMELAB_MCP_PATH,
    STACKKIT_MCP_COMMAND,
    mcpReach,
    reachesCloud,
    reachesLocal,
    starterPromptIds,
  } from "#lib/settings/mcp-connect.js";
  import { authStore } from "#lib/stores/auth.svelte.js";

  const STARTER_KEYS: Record<
    "homelab" | "paperwork" | "dashboard",
    MessageKey
  > = {
    homelab: "settings.agents.starters.homelab",
    paperwork: "settings.agents.starters.paperwork",
    dashboard: "settings.agents.starters.dashboard",
  };

  let cloudLinked = $state(false);
  let origin = $state("");
  let copied = $state<string | null>(null);

  const fullLocal = $derived(
    $dataProfileState.status === "resolved" &&
      $dataProfileState.profile.loc === "local",
  );
  const reach = $derived(
    mcpReach({
      deploymentMode:
        authStore.deploymentMode === "saas" ? "saas" : "self-hosted",
      cloudLinked,
      fullLocal,
    }),
  );
  const starters = $derived(starterPromptIds(reach));

  onMount(() => {
    origin = window.location.origin;
    void loadDataProfile();
    if (authStore.deploymentMode === "saas") return;
    let active = true;
    getCloudLinkStatus()
      .then((status) => {
        if (active) cloudLinked = status.linked === true;
      })
      .catch(() => {
        if (active) cloudLinked = false;
      });
    return () => {
      active = false;
    };
  });

  async function copy(id: string, text: string) {
    try {
      await navigator.clipboard.writeText(text);
      copied = id;
      setTimeout(() => {
        if (copied === id) copied = null;
      }, 2000);
    } catch {
      copied = null;
    }
  }
</script>

{#snippet copyable(id: string, text: string)}
  <div class="flex min-w-0 items-center gap-2">
    <code
      class="min-w-0 flex-1 break-all rounded-md border border-border bg-muted px-2 py-1 font-mono text-xs"
      data-testid={`settings-agents-${id}-value`}>{text}</code
    >
    <Button
      variant="ghost"
      size="sm"
      testId={`settings-agents-${id}-copy`}
      ariaLabel={`${tr("ui.common.copy")}: ${text}`}
      onclick={() => void copy(id, text)}
    >
      {#if copied === id}<Check size={14} aria-hidden="true" />{:else}<Copy
          size={14}
          aria-hidden="true"
        />{/if}
      {copied === id ? tr("settings.agents.copied") : tr("ui.common.copy")}
    </Button>
  </div>
{/snippet}

<SettingsSection
  id="agents"
  title={tr("settings.agents.title")}
  lead={reach === "full-local"
    ? tr("settings.agents.fullLocalLead")
    : tr("settings.agents.lead")}
>
  {#if reachesCloud(reach)}
    <SettingsRow
      label={tr("settings.agents.cloud.label")}
      description={tr("settings.agents.cloud.description")}
      layout="stack"
    >
      {@render copyable("cloud", CLOUD_MCP_ADDRESS)}
    </SettingsRow>
  {/if}
  {#if reachesLocal(reach)}
    {#if origin}
      <SettingsRow
        label={tr("settings.agents.homelab.label")}
        description={tr("settings.agents.homelab.description")}
        layout="stack"
      >
        {@render copyable("homelab", `${origin}${HOMELAB_MCP_PATH}`)}
      </SettingsRow>
    {/if}
    <SettingsRow
      label={tr("settings.agents.stackkit.label")}
      description={tr("settings.agents.stackkit.description")}
      layout="stack"
    >
      {@render copyable("stackkit", STACKKIT_MCP_COMMAND)}
    </SettingsRow>
  {/if}
  <SettingsRow label={tr("settings.agents.starters.title")} layout="stack">
    <div class="grid min-w-0 gap-2">
      <ul class="grid gap-2" data-testid="settings-agents-starters">
        {#each starters as id (id)}
          <li
            class="rounded-md border border-border bg-muted px-3 py-2 text-sm"
            data-starter={id}
          >
            {tr(STARTER_KEYS[id])}
          </li>
        {/each}
      </ul>
      {#if starters.includes("dashboard")}
        <p class="text-xs text-muted-foreground">
          {tr("settings.agents.starters.household")}
        </p>
      {/if}
    </div>
  </SettingsRow>
</SettingsSection>
