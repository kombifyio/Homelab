<script lang="ts">
  import { untrack } from "svelte";
  import {
    SettingsRow,
    type SettingsRowFact,
  } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import {
    ConnectorPairingError,
    createConnectorPairing,
    type ConnectorPairing,
  } from "#lib/api/connector-pairing.js";
  import type { GuardConnector } from "#lib/api/guard.js";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { isGatewayDataPlane } from "#lib/stores/deploymentMode.js";

  /**
   * The kombify connector of a server, as its Guard reports it. Everything that
   * changes it is a command the owner runs on the server. The pairing text is a
   * secret of this page: it is copied, never shown, and goes with the row.
   */
  let {
    serverId,
    serverName = "",
    connector,
  }: {
    serverId: string;
    serverName?: string;
    connector: GuardConnector;
  } = $props();

  // Homelab installs StackKits here and puts no `stackkit` on the command path.
  const STACKKIT = "sudo /app/.stackkit/bin/stackkit";
  const PAIR = `${STACKKIT} connector pair`;
  const REMOVE = `${STACKKIT} connector remove`;

  const STATES: Record<
    GuardConnector["state"],
    { text: MessageKey; command?: string }
  > = {
    not_supported: { text: "ui.serverAccess.connectorNotSupported" },
    off: {
      text: "ui.serverAccess.connectorOff",
      command: `${STACKKIT} connector enable`,
    },
    waiting_for_pairing: {
      text: "ui.serverAccess.connectorHelp",
      command: PAIR,
    },
    running: { text: "ui.serverAccess.connectorRunning" },
    problem: {
      text: "ui.serverAccess.connectorStopped",
      command: "sudo journalctl -u stackkit-host-connector.service",
    },
    unknown: { text: "ui.serverAccess.connectorUnknown" },
  };
  const REASONS: Record<string, { text: MessageKey; command?: string }> = {
    connector_pairing_ended: {
      text: "ui.serverAccess.connectorEnded",
      command: REMOVE,
    },
    connector_self_installed: {
      text: "ui.serverAccess.connectorSelfInstalled",
      command: REMOVE,
    },
    connector_unverified: { text: "ui.serverAccess.connectorUnverified" },
  };

  const shown = $derived(
    REASONS[connector.reason_code ?? ""] ?? STATES[connector.state],
  );
  const pairable = $derived(shown.command === PAIR);
  const facts = $derived<SettingsRowFact[]>(
    connector.observed_at
      ? [
          {
            label: tr("ui.serverAccess.connectorReported"),
            value: formatDateTime(connector.observed_at),
          },
        ]
      : [],
  );

  let pairing = $state.raw<ConnectorPairing | null>(null);
  let creating = $state(false);
  let copied = $state<"command" | "pairing" | "">("");
  let problem = $state<MessageKey | null>(null);
  /** Counts the servers shown: an answer for an earlier one is dropped. */
  let generation = 0;

  $effect(() => {
    void serverId;
    void pairable;
    return untrack(() => () => {
      generation++;
      pairing = null;
      creating = false;
      copied = "";
      problem = null;
    });
  });

  $effect(() => {
    if (!pairing) return;
    const timer = setTimeout(
      () => {
        pairing = null;
        problem = "ui.serverAccess.connectorPairExpired";
      },
      Math.max(0, Date.parse(pairing.expiresAt) - Date.now()),
    );
    return () => clearTimeout(timer);
  });

  async function create(): Promise<void> {
    const mine = ++generation;
    creating = true;
    problem = null;
    copied = "";
    try {
      const created = await createConnectorPairing(serverId, serverName);
      if (mine === generation) pairing = created;
    } catch (cause) {
      if (mine === generation)
        problem =
          cause instanceof ConnectorPairingError
            ? cause.messageKey
            : "ui.serverAccess.connectorPairFailed";
    }
    if (mine === generation) creating = false;
  }

  async function copy(text: string, what: "command" | "pairing") {
    const mine = generation;
    let done = true;
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      done = false;
    }
    if (mine !== generation) return;
    copied = done ? what : "";
    problem = done
      ? null
      : what === "pairing"
        ? "ui.serverAccess.connectorPairCopyFailed"
        : "connect.copyFailed";
  }
</script>

<SettingsRow
  label={tr("ui.serverAccess.connector")}
  description={tr(shown.text)}
  facts={facts.length > 0 ? facts : undefined}
  align="start"
  narrow="below"
>
  <span
    class="text-sm text-muted-foreground"
    role="status"
    data-testid="server-connector-state"
    data-state={connector.state}
  >
    {tr(`ui.serverAccess.connectorState.${connector.state}`)}
  </span>
  {#if shown.command}
    {@const command = shown.command}
    {#if pairable}
      <p class="basis-full text-sm text-muted-foreground">
        {tr(
          $isGatewayDataPlane
            ? "ui.serverAccess.connectorPairHelp"
            : "ui.serverAccess.connectorPairStudio",
        )}
      </p>
    {/if}
    <pre
      dir="ltr"
      class="basis-full whitespace-pre-wrap break-words rounded-md bg-muted p-3 text-xs"
      data-testid="server-connector-command"><code>{command}</code></pre>
    <Button
      testId="server-connector-copy"
      onclick={() => void copy(command, "command")}
    >
      {tr(
        copied === "command" ? "settings.agents.copied" : "connect.copyCommand",
      )}
    </Button>
    {#if pairable && $isGatewayDataPlane}
      {#if pairing}
        {@const text = pairing.text}
        <Button
          variant="primary"
          testId="server-connector-pairing-copy"
          onclick={() => void copy(text, "pairing")}
        >
          {tr(
            copied === "pairing"
              ? "settings.agents.copied"
              : "ui.serverAccess.connectorPairCopy",
          )}
        </Button>
        <p class="basis-full text-sm" role="status">
          {tr("ui.serverAccess.connectorPairValid", {
            at: formatDateTime(pairing.expiresAt, { timeStyle: "short" }),
          })}
        </p>
      {:else}
        <Button
          variant="primary"
          testId="server-connector-pairing-create"
          disabled={creating}
          onclick={() => void create()}
        >
          {tr(
            creating
              ? "ui.serverAccess.connectorPairCreating"
              : "ui.serverAccess.connectorPairCreate",
          )}
        </Button>
      {/if}
    {/if}
    {#if connector.reason_code !== "connector_stopped"}
      <p class="basis-full text-sm text-muted-foreground">
        {tr("ui.serverAccess.connectorNextReport")}
      </p>
    {/if}
  {/if}
  {#if problem}
    <p
      class="basis-full text-sm text-destructive"
      role="alert"
      data-testid="server-connector-problem"
    >
      {tr(problem)}
    </p>
  {/if}
</SettingsRow>
