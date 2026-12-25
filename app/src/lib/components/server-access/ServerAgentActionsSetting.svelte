<script lang="ts">
  import { untrack } from "svelte";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    getServerAgentActions,
    setServerAgentActions,
  } from "#lib/api/server-access.js";

  /**
   * The owner's switch for the changes agents start on one server. Off
   * refuses all of them; reading and the owner's own actions go on. A state
   * Homelab cannot read is shown as such, never as on or off.
   */
  let { serverId }: { serverId: string } = $props();

  let enabled = $state<boolean | null>(null);
  let loading = $state(true);
  let saving = $state(false);
  // Why the state is unknown, and why the last change was not made.
  let unreadable = $state<MessageKey | null>(null);
  let refused = $state<MessageKey | null>(null);
  let generation = 0;
  const switchId = $derived(`server-agent-actions-${serverId}`);

  function reasonOf(cause: unknown): string | undefined {
    const details = parseApiError(cause).details as
      { reason_code?: string } | null | undefined;
    return details?.reason_code;
  }

  // Anything but a plain true or false is no state to show.
  function stateOf(answer: { enabled?: unknown }): boolean {
    if (typeof answer?.enabled !== "boolean") {
      throw new Error("the agent actions answer carries no state");
    }
    return answer.enabled;
  }

  async function load() {
    const mine = ++generation;
    loading = true;
    try {
      const next = stateOf(await getServerAgentActions(serverId));
      if (mine !== generation) return;
      enabled = next;
      unreadable = null;
    } catch (cause) {
      if (mine !== generation) return;
      enabled = null;
      unreadable =
        reasonOf(cause) === "agent_actions_state_unavailable"
          ? "ui.serverAccess.agentActionsStateUnavailable"
          : "ui.serverAccess.agentActionsLoadFailed";
    }
    loading = false;
  }

  // Reading again is a fresh look: what an earlier change answered is over.
  function reload() {
    refused = null;
    void load();
  }

  async function save(next: boolean) {
    const mine = ++generation;
    const server = serverId;
    saving = true;
    refused = null;
    try {
      const saved = stateOf(await setServerAgentActions(serverId, next));
      if (mine !== generation) return;
      enabled = saved;
      unreadable = null;
    } catch (cause) {
      if (mine !== generation) return;
      refused =
        reasonOf(cause) === "owner_session_required"
          ? "ui.serverAccess.agentActionsOwnerOnly"
          : "ui.serverAccess.agentActionsNotSaved";
      // The switch shows the state the server holds, never an assumed one.
      await load();
      if (server !== serverId) return;
      // An answer lost on the way back: the change was made after all.
      if (enabled === next) refused = null;
    }
    saving = false;
  }

  $effect(() => {
    void serverId;
    untrack(() => {
      enabled = null;
      saving = false;
      unreadable = null;
      refused = null;
      void load();
    });
  });
</script>

<SettingsRow
  label={tr("ui.serverAccess.agentActions")}
  description={tr(unreadable ?? "ui.serverAccess.agentActionsHelp")}
  for={enabled === null ? undefined : switchId}
>
  {#if enabled !== null}
    <Switch
      id={switchId}
      testId="server-agent-actions-switch"
      checked={enabled}
      disabled={saving}
      onchange={(next) => void save(next)}
      onText={tr("switch.on")}
      offText={tr("switch.off")}
    />
  {:else if loading}
    <span class="text-sm text-muted-foreground" role="status">
      {tr("common.loading")}
    </span>
  {:else}
    <span
      class="text-sm text-muted-foreground"
      role="status"
      data-testid="server-agent-actions-unreadable"
    >
      {tr("ui.serverAccess.agentActionsUnreadable")}
    </span>
    <Button variant="secondary" disabled={saving} onclick={reload}>
      {tr("common.retry")}
    </Button>
    {#if unreadable === "ui.serverAccess.agentActionsStateUnavailable"}
      <!-- A stored value Homelab cannot read stays unreadable; writing Off replaces it. -->
      <Button
        variant="secondary"
        disabled={saving}
        onclick={() => void save(false)}
        testId="server-agent-actions-turn-off"
      >
        {tr("ui.serverAccess.agentActionsTurnOff")}
      </Button>
    {/if}
  {/if}
  {#if refused}
    <p
      class="basis-full text-sm text-destructive"
      role="alert"
      data-testid="server-agent-actions-refused"
    >
      {tr(refused)}
    </p>
  {/if}
</SettingsRow>
