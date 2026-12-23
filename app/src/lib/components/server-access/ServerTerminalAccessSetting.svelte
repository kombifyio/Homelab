<script lang="ts">
  import { untrack } from "svelte";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import Switch from "#lib/components/ui/Switch.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    getServerAccess,
    setServerTerminalAccess,
    type ServerAccess,
  } from "#lib/api/server-access.js";
  import { terminalFactText } from "./terminal-facts.js";

  /**
   * The owner's switch for both browser terminals of one server (design 6.9):
   * the server shell and the application terminal. The application
   * terminal's reason reports the switch first.
   *
   * Without the guard_terminal_relay flag the row appears only for a server
   * still turned off (the flag was withdrawn after the owner turned it off),
   * and it can only turn the terminals back on; turning off needs the flag.
   */
  let { serverId, factsShown }: { serverId: string; factsShown: boolean } =
    $props();

  let access = $state<ServerAccess | null>(null);
  let saving = $state(false);
  let error = $state<string | null>(null);
  let generation = 0;
  const switchId = $derived(`server-terminal-access-${serverId}`);
  const enabled = $derived(
    access?.application_terminal.reason !== "turned_off",
  );
  // The server's own switch overrides this one; it is said beside it.
  const hostOff = $derived(
    factsShown && access?.application_terminal.reason === "host_turned_off",
  );
  // Without the flag: shown once the server reads off, kept after it is
  // turned back on so the row does not vanish under the hand.
  let recovering = $state(false);
  $effect(() => {
    if (!factsShown && access && !enabled) recovering = true;
  });
  const shown = $derived(factsShown || recovering);

  async function load() {
    const mine = ++generation;
    try {
      const next = await getServerAccess(serverId);
      if (mine === generation) access = next;
    } catch (cause) {
      if (mine === generation) error = parseApiError(cause).message;
    }
  }

  async function save(next: boolean) {
    saving = true;
    error = null;
    try {
      generation++;
      access = await setServerTerminalAccess(serverId, next);
    } catch (cause) {
      error = parseApiError(cause).message;
      // The switch shows the state the server holds, never an assumed one.
      await load();
    } finally {
      saving = false;
    }
  }

  $effect(() => {
    void serverId;
    untrack(() => {
      access = null;
      error = null;
      recovering = false;
      void load();
    });
  });
</script>

{#if shown}
  <SettingsRow
    label={tr("ui.serverAccess.terminalAccess")}
    description={error ??
      (hostOff ? terminalFactText("host_turned_off") : undefined)}
    for={access ? switchId : undefined}
  >
    {#if access}
      <Switch
        id={switchId}
        testId="server-terminal-access-switch"
        checked={enabled}
        disabled={saving || (!factsShown && enabled)}
        onchange={(next) => void save(next)}
        onText={tr("switch.on")}
        offText={tr("switch.off")}
      />
    {:else if !error}
      <span class="text-sm text-muted-foreground" role="status">
        {tr("common.loading")}
      </span>
    {/if}
  </SettingsRow>
{/if}
