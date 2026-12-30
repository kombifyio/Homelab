<!--
  Read-only connections to a Home Assistant, and what disconnecting one means.
  It ends the access kombify holds; the token itself belongs to Home Assistant
  and stays valid there, so this never reads as if it were deleted remotely.
-->
<script lang="ts">
  import { onMount, tick } from "svelte";
  import {
    inOrder,
    isRefusal,
    type RetainedCopies,
  } from "#lib/adoption/own-copies.js";
  import { notEnded, readAgain } from "#lib/adoption/retained-copies.svelte.js";
  import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
  import {
    creationPath,
    creationReadPath,
    recheckPageAccount,
  } from "#lib/auth/account-change.svelte.js";
  import { CSRF_INVALID_TOKEN_CODE, fetchApi, get } from "#lib/api/client.js";
  import { isCreationAccountChanged, parseApiError } from "#lib/api/errors.js";
  import HomeAssistantBackupApproval from "#lib/components/HomeAssistantBackupApproval.svelte";
  import HomeAssistantCopies from "#lib/components/HomeAssistantCopies.svelte";
  import HouseholdRoomsLink from "#lib/components/HouseholdRoomsLink.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";

  interface Props {
    /** Offers the way to the rooms, unless the page already does. */
    rooms?: boolean;
  }
  let { rooms = false }: Props = $props();

  interface Connection {
    source: "operator_file" | "link";
    stack_id: string;
    stack_name: string;
    binding_ref?: string;
    server_id?: string;
    address: string;
    detached: boolean;
  }

  const SOURCE: Record<Connection["source"], MessageKey> = {
    operator_file: "ui.homeAssistantConnections.file",
    link: "ui.homeAssistantConnections.link",
  };
  const EFFECT: Record<Connection["source"], MessageKey> = {
    operator_file: "ui.homeAssistantConnections.fileEffect",
    link: "ui.homeAssistantConnections.linkEffect",
  };

  let connections = $state<Connection[]>([]);
  let retained = $state<RetainedCopies[]>([]);
  let asking = $state("");
  let busy = $state(false);
  let error = $state("");
  // Loading again is no retry of a change that failed.
  let unread = $state(false);
  let done = $state<{ item: Connection; detached: boolean } | null>(null);
  let section = $state<HTMLElement>();

  // The pressed button disappears each time, so focus follows to what replaced it.
  async function focusOn(selector: string) {
    await tick();
    section?.querySelector<HTMLElement>(selector)?.focus();
  }
  function ask(item: Connection | null) {
    if (busy) return;
    const row = (item ? id(item) : asking).replace(/["\\]/g, "\\$&");
    asking = item ? id(item) : "";
    void focusOn(
      `[data-connection="${row}"] ${item ? "[data-question]" : "button"}`,
    );
  }
  // An address reads left to right also inside a right-to-left sentence.
  const isolated = (address: string) =>
    String.fromCodePoint(0x2066) + address + String.fromCodePoint(0x2069);
  const label = (key: MessageKey, item: Connection) =>
    `${tr(key)}: ${isolated(item.address)}`;

  const id = (item: Connection) =>
    JSON.stringify([
      item.source,
      item.stack_id,
      item.binding_ref ?? item.server_id,
    ]);

  const turn = inOrder();
  const differs = (now: unknown, shown: unknown) =>
    JSON.stringify(now) !== JSON.stringify(shown);
  /** `quiet` keeps what is shown when there is no answer. */
  async function load(quiet = false) {
    retained = notEnded(retained);
    if (!quiet) {
      error = "";
      unread = false;
    }
    const first = turn();
    try {
      const read = await get<{
        connections: Connection[];
        retained_copies: RetainedCopies[];
      }>(await creationReadPath("/api/v1/home-assistant/connections"));
      await recheckPageAccount();
      if (!first()) return;
      if (
        read.connections.some(
          (item) => item.source !== "operator_file" && item.source !== "link",
        )
      ) {
        throw new Error("Unknown Home Assistant connection");
      }
      // Unchanged entries stay the same ones, so an open review or a running
      // check below them goes on.
      if (differs(read.connections, connections))
        connections = read.connections;
      const offered = notEnded(read.retained_copies);
      if (differs(offered, retained)) retained = offered;
      if (unread) error = "";
      unread = false;
    } catch (cause) {
      if (isSessionRenewalPending(cause)) {
        if (!quiet) {
          error = tr("sessionRenewal.pending");
          unread = true;
        }
        return;
      }
      const refused = isRefusal(cause) || parseApiError(cause).status === 409;
      if (refused && !first()) return;
      if (refused) {
        connections = [];
        asking = "";
        done = null;
      }
      retained = refused ? [] : notEnded(retained);
      if (quiet && !refused) return;
      error = tr(
        isCreationAccountChanged(cause)
          ? "ui.homeAssistantMove.accountUnverified"
          : "ui.homeAssistantConnections.loadFailed",
      );
      unread = true;
    }
  }
  readAgain(
    () => retained,
    () => void load(true),
  );

  async function change(item: Connection, action: "detach" | "reattach") {
    if (busy) return;
    busy = true;
    error = "";
    done = null;
    try {
      const [endpoint, body] =
        item.source === "link"
          ? [
              "/api/v1/registry/services/home-assistant/detach",
              {
                stack_id: item.stack_id,
                server_id: item.server_id,
              },
            ]
          : [
              `/api/v1/home-assistant/owners/${action}`,
              {
                stack_id: item.stack_id,
                binding_ref: item.binding_ref,
              },
            ];
      if (action === "reattach") await recheckPageAccount("decision");
      await fetchApi(creationPath(endpoint, action === "detach"), {
        method: "POST",
        body: JSON.stringify(body),
        once: true,
      });
    } catch (cause) {
      if (isCreationAccountChanged(cause)) {
        // Retire reads that were already in flight for the previous view.
        turn()();
        connections = [];
        retained = [];
        asking = "";
        error = tr("ui.homeAssistantMove.accountUnverified");
        unread = true;
        busy = false;
        return;
      }
      if (isSessionRenewalPending(cause)) {
        error = tr("sessionRenewal.pending");
      } else {
        const refused = parseApiError(cause);
        const personal =
          (refused.details as { reason_code?: unknown } | null | undefined)
            ?.reason_code === "household_decision_required";
        error = tr(
          action === "detach"
            ? personal
              ? "ui.homeAssistantConnections.disconnectOwner"
              : "ui.homeAssistantConnections.disconnectFailed"
            : refused.isForbidden && refused.code !== CSRF_INVALID_TOKEN_CODE
              ? "ui.homeAssistantConnections.reconnectOwner"
              : "ui.homeAssistantConnections.reconnectFailed",
        );
      }
      unread = false;
      busy = false;
      return;
    }
    asking = "";
    done = { item, detached: action === "detach" };
    try {
      await load();
    } finally {
      busy = false;
    }
    void focusOn("[role=status]");
  }

  onMount(() => void load());
</script>

{#if connections.length > 0 || error || done}
  <section
    bind:this={section}
    class="mt-8 space-y-3"
    aria-labelledby="home-assistant-connections"
    data-testid="home-assistant-connections"
  >
    <h2 id="home-assistant-connections" class="text-lg font-semibold">
      {tr("ui.homeAssistantConnections.title")}
    </h2>
    {#if connections.length > 0}
      <p class="text-sm text-muted-foreground">
        {tr("ui.homeAssistantConnections.intro")}
      </p>
    {/if}
    {#if error}
      <ErrorCallout
        testId="home-assistant-connections-error"
        message={error}
        onRetry={unread ? () => void load() : null}
        retryLabel={tr("ui.login.tryAgain")}
      />
    {/if}
    <div class="text-sm outline-none" role="status" tabindex="-1">
      {#if done}
        <p>
          {tr(
            done.detached
              ? "ui.homeAssistantConnections.done"
              : "ui.homeAssistantConnections.reconnected",
            { address: isolated(done.item.address) },
          )}
        </p>
        {#if done.detached && done.item.source !== "link"}<p>
            {tr("ui.homeAssistantConnections.tokenStays")}
          </p>{/if}
      {/if}
    </div>
    <ul class="space-y-3">
      {#each connections as item (id(item))}
        <li
          class="space-y-3 rounded-xl border border-border bg-card p-4 text-sm"
          data-connection={id(item)}
        >
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div class="min-w-0">
              <p class="break-all font-medium" dir="ltr">{item.address}</p>
              <p class="break-words text-muted-foreground">
                {[
                  item.stack_name,
                  item.source === "operator_file" ? item.binding_ref : "",
                ]
                  .filter(Boolean)
                  .join(", ")}
              </p>
              <p class="text-muted-foreground">
                {tr(
                  item.detached
                    ? "ui.homeAssistantConnections.detached"
                    : SOURCE[item.source],
                )}
              </p>
            </div>
            {#if item.detached}
              <Button
                variant="secondary"
                disabled={busy}
                onclick={() => void change(item, "reattach")}
                testId="connection-reconnect"
                ariaLabel={label("ui.homeAssistantConnections.reconnect", item)}
                >{tr("ui.homeAssistantConnections.reconnect")}</Button
              >
            {:else if asking !== id(item)}
              <Button
                variant="secondary"
                disabled={busy}
                onclick={() => ask(item)}
                testId="connection-disconnect"
                ariaLabel={label(
                  "ui.homeAssistantConnections.disconnect",
                  item,
                )}>{tr("ui.homeAssistantConnections.disconnect")}</Button
              >
            {/if}
          </div>
          {#if asking === id(item) && !item.detached}
            <div
              class="space-y-2 border-t border-border pt-3 outline-none"
              tabindex="-1"
              data-question
            >
              <p>{tr(EFFECT[item.source])}</p>
              {#if item.source !== "link"}<p>
                  {tr("ui.homeAssistantConnections.tokenStays")}
                </p>{/if}
              <div class="flex flex-wrap gap-2">
                <Button
                  variant="primary"
                  disabled={busy}
                  onclick={() => void change(item, "detach")}
                  testId="connection-confirm"
                  >{tr("ui.homeAssistantConnections.disconnect")}</Button
                >
                <Button
                  variant="ghost"
                  disabled={busy}
                  onclick={() => ask(null)}>{tr("common.cancel")}</Button
                >
              </div>
            </div>
          {/if}
          {#if item.source === "operator_file" && item.binding_ref}
            <HomeAssistantBackupApproval
              connection={{
                stack_id: item.stack_id,
                binding_ref: item.binding_ref,
              }}
              detached={item.detached}
              disconnecting={asking === id(item)}
              onDetached={() => void load()}
            />
            <HomeAssistantCopies
              connection={{
                stack_id: item.stack_id,
                binding_ref: item.binding_ref,
              }}
            />
          {/if}
        </li>
      {/each}
    </ul>
    {#if rooms && connections.length > 0}<HouseholdRoomsLink />{/if}
  </section>
{/if}

<!-- A removed homelab is no connection: its copies can be fetched, nothing else. -->
{#each retained as item (JSON.stringify([item.stack_id, item.binding_ref]))}
  <HomeAssistantCopies connection={item} ended={item} />
{/each}
