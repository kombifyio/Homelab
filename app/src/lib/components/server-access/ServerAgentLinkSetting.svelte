<script lang="ts">
  import { untrack } from "svelte";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    lookAtAgentLink,
    requestAgentLinkConfirmation,
  } from "#lib/api/guard.js";
  import {
    getCanonicalServer,
    listCanonicalServers,
    type CanonicalAgentLink,
    type CanonicalServer,
  } from "#lib/api/registry.js";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  /**
   * Whether the owner's assistant may act for them on this server. The owner
   * allows it once with the passkey in the Hub; this row says when that is
   * open, leads there and asks for it again. The server knows the answer first,
   * so the row has it read when it is opened or seen again. Shows nothing on a
   * server that has nothing to confirm, and with `openOnly` only what waits for
   * the owner.
   */
  let {
    serverId = "",
    stackId = "",
    openOnly = false,
  }: { serverId?: string; stackId?: string; openOnly?: boolean } = $props();

  const TEXTS: Record<
    CanonicalAgentLink["state"],
    { state: MessageKey; help: MessageKey }
  > = {
    preparing: {
      state: "ui.serverAccess.assistantState.preparing",
      help: "ui.serverAccess.assistantPreparing",
    },
    awaiting_confirmation: {
      state: "ui.serverAccess.assistantState.awaiting",
      help: "ui.serverAccess.assistantAwaiting",
    },
    not_confirmed: {
      state: "ui.serverAccess.assistantState.notConfirmed",
      help: "ui.serverAccess.assistantNotConfirmed",
    },
    linked: {
      state: "ui.serverAccess.assistantState.linked",
      help: "ui.serverAccess.assistantLinked",
    },
    failed: {
      state: "ui.serverAccess.assistantState.failed",
      help: "ui.serverAccess.assistantFailed",
    },
    withdrawal_open: {
      state: "ui.serverAccess.assistantState.withdrawalOpen",
      help: "ui.serverAccess.assistantWithdrawalOpen",
    },
  };
  const REASONS: Record<string, MessageKey> = {
    agent_link_server_offline: "ui.serverAccess.assistantReason.offline",
    agent_link_update_required: "ui.serverAccess.assistantReason.update",
    agent_link_server_mismatch: "ui.serverAccess.assistantReason.update",
    agent_link_request_refused: "ui.serverAccess.assistantReason.update",
    agent_link_authority_unavailable: "ui.serverAccess.assistantReason.setup",
    agent_link_account_unavailable: "ui.serverAccess.assistantReason.account",
    agent_link_asked_too_often: "ui.serverAccess.assistantReason.askedTooOften",
    agent_link_confirmation_unavailable: "ui.serverAccess.assistantReason.hub",
    agent_link_confirmation_rejected:
      "ui.serverAccess.assistantReason.rejected",
  };
  const SOON_MS = 5_000;
  const LATER_MS = 30_000;
  /** How often an open question has the server's own state read. */
  const LOOK_MS = 20_000;
  /** And one that ran out: the use of an app may have opened it again there. */
  const LOOK_AGAIN_MS = 60_000;

  let server = $state.raw<CanonicalServer | null>(null);
  let asking = $state(false);
  let problem = $state<MessageKey | null>(null);
  /** Counts the servers shown: an answer for an earlier one is dropped. */
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let lookedAt = 0;

  const link = $derived(server?.reach?.agent_link);
  const shown = $derived(
    openOnly &&
      link?.state !== "awaiting_confirmation" &&
      link?.state !== "not_confirmed"
      ? undefined
      : link,
  );
  /** A server that cannot be asked again before it is updated. */
  const oldServer = $derived(
    shown?.state === "not_confirmed" && Boolean(shown.reason_code),
  );
  /** The apps on this server offer more than the owner confirmed. */
  const moreRights = $derived(
    shown?.state === "linked" && Boolean(shown.reason_code),
  );
  const askable = $derived(
    moreRights ||
      shown?.state === "failed" ||
      (shown?.state === "not_confirmed" && !oldServer),
  );
  const help = $derived.by(() => {
    if (!shown) return "";
    if (oldServer) return tr("ui.serverAccess.assistantNotConfirmedOld");
    if (moreRights) return tr("ui.serverAccess.assistantMoreRights");
    const reason = shown.state === "failed" && REASONS[shown.reason_code ?? ""];
    return tr(reason || TEXTS[shown.state].help);
  });
  const hub = $derived.by(() => {
    const domain = server?.capabilities?.home_names?.domain;
    return domain ? `https://base.${domain}/device/` : "";
  });

  async function read(): Promise<void> {
    clearTimeout(timer);
    const mine = generation;
    try {
      const next = serverId
        ? await getCanonicalServer(serverId)
        : (await listCanonicalServers(stackId)).find((one) => one.worker_id);
      if (mine !== generation) return;
      server = next ?? null;
    } catch {
      // The last known state stays; the next read answers.
      if (mine !== generation) return;
    }
    look();
    const state = server?.reach?.agent_link?.state;
    const looking = Date.now() - lookedAt < LOOK_MS;
    if (!looking && (state === "linked" || (!state && !openOnly))) return;
    timer = setTimeout(
      () => void read(),
      looking || state === "preparing" || state === "awaiting_confirmation"
        ? SOON_MS
        : LATER_MS,
    );
  }

  /** The next reads show what the server answers; without one the regular check does. */
  function look(): void {
    const known = server?.reach?.agent_link;
    const since = Date.now() - lookedAt;
    const due =
      known?.state === "awaiting_confirmation"
        ? since >= LOOK_MS
        : known?.state === "not_confirmed" && !known.reason_code
          ? since >= LOOK_AGAIN_MS
          : known?.state === "linked" && !lookedAt;
    if (!server || !due || document.visibilityState !== "visible") return;
    lookedAt = Date.now();
    lookAtAgentLink(server.id).catch(() => {});
  }

  function seen(): void {
    if (document.visibilityState !== "visible" || !(serverId || stackId))
      return;
    lookedAt = 0;
    void read();
  }

  async function ask(): Promise<void> {
    if (!server) return;
    const mine = generation;
    asking = true;
    problem = null;
    try {
      const reach = await requestAgentLinkConfirmation(server.id);
      if (mine !== generation) return;
      server = { ...server, reach };
    } catch (cause) {
      if (mine !== generation) return;
      const details = parseApiError(cause).details as
        { reason_code?: string } | null | undefined;
      problem =
        details?.reason_code === "owner_session_required"
          ? "ui.serverAccess.agentActionsOwnerOnly"
          : details?.reason_code === "agent_link_too_soon"
            ? "ui.serverAccess.assistantTooSoon"
            : "ui.serverAccess.assistantAskFailed";
    }
    asking = false;
    void read();
  }

  $effect(() => {
    void serverId;
    void stackId;
    return untrack(() => {
      server = null;
      asking = false;
      problem = null;
      lookedAt = 0;
      if (serverId || stackId) void read();
      return () => {
        generation++;
        clearTimeout(timer);
      };
    });
  });
</script>

<svelte:document onvisibilitychange={seen} />

{#if shown}
  <SettingsRow
    label={tr("ui.serverAccess.assistant")}
    description={help}
    align="start"
    narrow="below"
  >
    <span
      class="text-sm text-muted-foreground"
      role="status"
      data-testid="server-assistant-state"
      data-state={shown.state}
    >
      {tr(TEXTS[shown.state].state)}
    </span>
    {#if shown.state === "awaiting_confirmation" && hub}
      <div data-testid="server-assistant-hub">
        <LinkButton variant="primary" href={hub} target="_blank">
          {tr("ui.serverAccess.assistantOpenHub")}
        </LinkButton>
      </div>
    {:else if askable}
      <Button
        variant="secondary"
        testId="server-assistant-ask"
        disabled={asking}
        onclick={() => void ask()}
      >
        {tr(
          shown.state === "failed"
            ? "common.retry"
            : moreRights
              ? "ui.serverAccess.assistantAskMore"
              : "ui.serverAccess.assistantAsk",
        )}
      </Button>
    {/if}
    {#if problem}
      <p
        class="basis-full text-sm text-destructive"
        role="alert"
        data-testid="server-assistant-problem"
      >
        {tr(problem)}
      </p>
    {/if}
  </SettingsRow>
{/if}
