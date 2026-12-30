<!--
  The person's own encrypted copies of one Home Assistant. The download is the
  browser's own; the link cannot promise an unchanged file, so only comparing
  the file the person then chooses counts as checked. That happens on this
  device. Fetching a copy needs neither an approval nor the connection.
-->
<script lang="ts">
  import { untrack } from "svelte";
  import { readAgain } from "#lib/adoption/retained-copies.svelte.js";
  import { isCreationAccountChanged, parseApiError } from "#lib/api/errors.js";
  import type { HomeAssistantEntry } from "#lib/adoption/backup-approval.js";
  import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
  import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
  import { matchesCopy } from "#lib/adoption/file-check.js";
  import {
    available,
    inOrder,
    isRefusal,
    linkOwnCopy,
    linkRefusal,
    readOwnCopies,
    stillListed,
    type OwnCopies,
    type OwnCopy,
    type RetainedCopies,
  } from "#lib/adoption/own-copies.js";
  import Button from "#lib/components/ui/Button.svelte";
  import {
    formatDateTime,
    formatNumber,
    formatPercent,
    tr,
    type MessageKey,
  } from "#lib/i18n.svelte.js";

  interface Props {
    connection: HomeAssistantEntry;
    /** The homelab of these copies was removed. */
    ended?: Pick<RetainedCopies, "stack_name" | "copies_until">;
  }
  let { connection, ended }: Props = $props();

  const uid = $props.id();
  /** A little less than the link lives, counted from when it was asked for. */
  const LINK_SHOWN_MS = 225_000;

  let own = $state<OwnCopies | null>(null);
  let unread = $state(false);
  // Keep only the positions. Going back must read today's access afresh.
  let pages = $state<string[]>([]);
  let paging = $state(false);
  /** The copies were shown and are no longer offered to this account. */
  let withdrawn = $state(false);
  let preparing = $state("");
  let link = $state<{
    of: OwnCopy;
    url: string;
    ends: number;
    expires: number;
  } | null>(null);
  let checking = $state<{ copy: string; percent: number } | null>(null);
  let result = $state<{ of: OwnCopy; text: MessageKey; good: boolean }>();
  /** One download or check at a time. What lost its turn changes nothing. */
  let turn: { of: OwnCopy; ends: AbortController } | undefined;
  let linkEnds: ReturnType<typeof setTimeout> | undefined;
  /** What is shown, until the entry changes or the page is left. */
  let view = {};
  let ask = inOrder();
  /** For whom and which store everything shown was read. */
  let offer = "";
  /** Until another person or store is offered, or the offer is taken back. */
  let period = {};
  const busy = $derived(preparing !== "" || checking !== null);

  function endTurn() {
    turn?.ends.abort();
    turn = undefined;
    preparing = "";
    checking = null;
    result = undefined;
  }
  function dropLink() {
    clearTimeout(linkEnds);
    link = null;
  }

  const size = (bytes: number) => {
    const [unit, by] =
      bytes >= 1e9
        ? ["gigabyte", 1e9]
        : bytes >= 1e6
          ? ["megabyte", 1e6]
          : ["kilobyte", 1e3];
    return formatNumber(bytes / Number(by), {
      style: "unit",
      unit: String(unit),
      maximumFractionDigits: 1,
    });
  };
  const time = (copy: OwnCopy) =>
    copy.taken_at
      ? formatDateTime(copy.taken_at)
      : tr("ui.homeAssistantConnections.copies.unknownTime");
  const label = (key: MessageKey, copy: OwnCopy) =>
    `${tr(key)}: ${time(copy)}, ${size(copy.size_bytes)}`;
  /** Says nothing about a copy that is not offered any more. */
  const say = (copy: OwnCopy, text: MessageKey, good = false) => {
    result =
      own && stillListed(own, copy) ? { of: copy, text, good } : undefined;
  };

  /** Invalidate pending reads, including ones sent on the previous page. */
  function clearPage(refused: boolean) {
    ask()();
    period = {};
    pages = [];
    withdrawn = refused && (offer !== "" || own !== null || withdrawn);
    own = null;
    unread = false;
    dropLink();
    endTurn();
  }

  /**
   * Reads what this account is offered now, whatever becomes of who asked for
   * it. Another person or store ends everything shown and under way, another
   * copy under the same ID ends what belongs to that one. Answers whether the
   * list is known.
   */
  async function read(): Promise<boolean> {
    const mine = view;
    const first = ask();
    let now: OwnCopies;
    try {
      now = await readOwnCopies(connection, pages.at(-1));
    } catch (cause) {
      if (view !== mine) return false;
      if (pages.length && parseApiError(cause).code === "copy_page_changed") {
        if (!first()) return false;
        clearPage(false);
        return read();
      }
      if (isRefusal(cause)) {
        if (first()) clearPage(true);
      } else if (!own && !withdrawn) unread = true;
      return false;
    }
    if (view !== mine) return false;
    // A later reading was answered before; that answer is what counts.
    if (!first()) return own !== null;
    show(now);
    return true;
  }

  async function goTo(next: string[]) {
    if (busy || paging) return;
    const mine = (view = {});
    ask = inOrder();
    period = {};
    dropLink();
    endTurn();
    own = null;
    pages = next;
    unread = withdrawn = false;
    paging = true;
    try {
      await read();
    } finally {
      if (view === mine) paging = false;
    }
  }

  function show(now: OwnCopies) {
    now = { ...now, copies: now.copies.filter(available) };
    const moved = offer !== "" && offer !== now.offer;
    if (link && (moved || !stillListed(now, link.of, link.expires))) dropLink();
    if (result && (moved || !stillListed(now, result.of))) result = undefined;
    if (turn && (moved || !stillListed(now, turn.of))) endTurn();
    if (moved) period = {};
    offer = now.offer;
    own = now;
    unread = withdrawn = false;
  }

  async function download(copy: OwnCopy) {
    if (busy) return;
    const seen = view;
    const asked = period;
    const mine = (turn = { of: copy, ends: new AbortController() });
    const current = () => turn === mine;
    preparing = copy.backup_operation_id;
    result = undefined;
    dropLink();
    const hideBy = Date.now() + LINK_SHOWN_MS;
    try {
      const { url, ends: expires } = await linkOwnCopy(connection, copy);
      const ends = Math.min(hideBy, expires);
      if (!current()) return;
      // The link can take a minute. Meanwhile another account can have signed in
      // or the store can have changed, so it only counts for what is offered now.
      const known = await read();
      if (!current()) return;
      await recheckPageAccount();
      if (!current()) return;
      const left = ends - Date.now();
      if (
        !known ||
        own?.store !== "stack" ||
        left <= 0 ||
        !stillListed(own, copy, expires)
      )
        throw new Error("the link is not confirmed");
      link = { of: copy, url, ends, expires };
      linkEnds = setTimeout(dropLink, left);
      const start = document.createElement("a");
      start.href = url;
      start.target = "_blank";
      start.rel = "noopener noreferrer";
      start.click();
    } catch (cause) {
      if (view !== seen) return;
      if (isRefusal(cause)) {
        // It says nothing about what was offered to someone else since.
        if (period !== asked) return;
        // Also a refusal that comes after this turn ended is one. No reading
        // from before it counts; what this account is still offered comes back
        // with the next one.
        clearPage(true);
        if (isCreationAccountChanged(cause)) return;
        const after = period;
        const known = await read();
        if (view !== seen || period !== after || turn || result) return;
        if (known) say(copy, linkRefusal(cause));
        return;
      }
      if (!current()) return;
      if (isSessionRenewalPending(cause)) {
        turn = undefined;
        preparing = "";
        say(copy, linkRefusal(cause));
        return;
      }
      // The entry or the store can have changed.
      await read();
      if (!current()) return;
      say(copy, linkRefusal(cause));
    }
    turn = undefined;
    preparing = "";
  }

  async function check(copy: OwnCopy, input: HTMLInputElement) {
    const file = input.files?.[0];
    // The same file can be chosen again.
    input.value = "";
    if (!file || busy) return;
    const mine = (turn = { of: copy, ends: new AbortController() });
    const current = () => turn === mine;
    result = undefined;
    checking = { copy: copy.backup_operation_id, percent: 0 };
    let found: "match" | "mismatch" | "unreadable";
    try {
      const same = await matchesCopy(file, copy, mine.ends.signal, (bytes) => {
        const percent = Math.floor((bytes / copy.size_bytes) * 100);
        if (current() && checking && percent !== checking.percent)
          checking.percent = percent;
      });
      found = same ? "match" : "mismatch";
    } catch {
      found = "unreadable";
    }
    if (!current()) return;
    // A check takes minutes. It only counts for a copy that is still offered.
    const known = await read();
    if (!current()) return;
    turn = undefined;
    checking = null;
    const text = known ? found : "unconfirmed";
    say(copy, `ui.homeAssistantConnections.copies.${text}`, text === "match");
  }

  function cancel(copy: OwnCopy) {
    endTurn();
    say(copy, "ui.homeAssistantConnections.copies.cancelled");
  }

  // The page reads its entries again; the same entry is no other one then.
  const entry = $derived(
    JSON.stringify([connection.stack_id, connection.binding_ref]),
  );
  $effect(() => {
    void entry;
    view = {};
    ask = inOrder();
    offer = "";
    pages = [];
    paging = false;
    untrack(() => void read());
    return () => {
      view = {};
      endTurn();
      dropLink();
      own = null;
      unread = withdrawn = false;
    };
  });

  readAgain(
    () => own?.copies ?? [],
    () => {
      // A sleeping device ran no timer. Drop expired copies and links
      // immediately, even when the network is unavailable.
      if (link && Date.now() >= link.ends) dropLink();
      if (own && own.copies.some((copy) => !available(copy))) show(own);
      void read();
    },
  );
</script>

{#if paging || unread || withdrawn || own?.copies.length || own?.next_cursor || pages.length}
  <section
    class={ended
      ? "mt-8 space-y-3 rounded-xl border border-border bg-card p-4 text-sm"
      : "space-y-3 border-t border-border pt-3"}
    aria-labelledby={`${uid}-title`}
    data-testid="home-assistant-copies"
  >
    <h3
      id={`${uid}-title`}
      class={ended ? "text-base font-medium" : "font-medium"}
    >
      {ended
        ? tr("ui.homeAssistantConnections.copies.endedTitle", {
            name: ended.stack_name,
          })
        : tr("ui.homeAssistantConnections.copies.title")}
    </h3>
    {#if paging}
      <p role="status">{tr("common.loadingShort")}</p>
    {:else if withdrawn}
      <p class="text-warning" role="status" data-testid="copies-withdrawn">
        {tr("ui.homeAssistantConnections.copies.withdrawn")}
      </p>
    {:else if unread}
      <p class="text-warning" role="status">
        {tr("ui.homeAssistantConnections.copies.unread")}
      </p>
      <Button
        variant="secondary"
        onclick={() => void read()}
        testId="home-assistant-copies-retry"
        >{tr("ui.homeAssistantConnections.backup.readAgain")}</Button
      >
    {:else if own}
      {#if ended}
        <p data-testid="copies-ended">
          {tr("ui.homeAssistantConnections.copies.ended", {
            date: formatDateTime(ended.copies_until),
          })}
        </p>
      {/if}
      <p class="text-muted-foreground">
        {tr(
          own.store === "assigned"
            ? "ui.homeAssistantConnections.copies.assigned"
            : "ui.homeAssistantConnections.copies.intro",
        )}
      </p>
      <ul class="divide-y divide-border">
        {#each own.copies as copy (copy.backup_operation_id)}
          {@const id = copy.backup_operation_id}
          <li class="space-y-2 py-3 first:pt-0 last:pb-0" data-copy={id}>
            <div class="flex flex-wrap items-center justify-between gap-3">
              <div>
                <p>{time(copy)}</p>
                {#if copy.copies_until && copy.copies_until !== ended?.copies_until}
                  <p data-testid="copy-available-until">
                    {tr("ui.homeAssistantConnections.copies.settingsUntil", {
                      date: formatDateTime(copy.copies_until),
                    })}
                  </p>
                {/if}
                <p class="text-muted-foreground">
                  {[
                    size(copy.size_bytes),
                    copy.core_version &&
                      tr("ui.homeAssistantConnections.copies.version", {
                        version: copy.core_version,
                      }),
                  ]
                    .filter(Boolean)
                    .join(" · ")}
                </p>
              </div>
              <div class="flex flex-wrap gap-2">
                {#if own.store === "stack"}
                  <Button
                    variant="secondary"
                    disabled={busy}
                    onclick={() => void download(copy)}
                    ariaLabel={label(
                      "ui.homeAssistantConnections.copies.download",
                      copy,
                    )}
                    testId="copy-download"
                    >{tr("ui.homeAssistantConnections.copies.download")}</Button
                  >
                {/if}
                {#if checking?.copy === id}
                  <Button
                    variant="ghost"
                    onclick={() => cancel(copy)}
                    testId="copy-check-cancel">{tr("common.cancel")}</Button
                  >
                {:else}
                  <input
                    id={`${uid}-${id}`}
                    type="file"
                    class="hidden"
                    disabled={busy}
                    onchange={(event) => void check(copy, event.currentTarget)}
                    data-testid="copy-file"
                  />
                  <Button
                    variant="secondary"
                    disabled={busy}
                    onclick={() =>
                      document.getElementById(`${uid}-${id}`)?.click()}
                    ariaLabel={label(
                      "ui.homeAssistantConnections.copies.check",
                      copy,
                    )}
                    testId="copy-check"
                    >{tr("ui.homeAssistantConnections.copies.check")}</Button
                  >
                {/if}
              </div>
            </div>
            {#if checking?.copy === id}
              <progress
                class="h-2 w-full accent-primary"
                max="100"
                value={checking.percent}
                aria-label={tr("ui.homeAssistantConnections.copies.check")}
              ></progress>
              <p class="text-muted-foreground">
                {tr("ui.homeAssistantConnections.copies.checking", {
                  percent: formatPercent(checking.percent),
                })}
              </p>
            {/if}
            <div role="status" class="space-y-1">
              {#if preparing === id}
                <p class="text-muted-foreground">
                  {tr("ui.homeAssistantConnections.copies.preparing")}
                </p>
              {/if}
              {#if link?.of.backup_operation_id === id}
                <p>
                  {tr("ui.homeAssistantConnections.copies.started")}
                  <a
                    class="text-primary underline"
                    href={link.url}
                    target="_blank"
                    rel="noopener noreferrer"
                    data-testid="copy-link"
                    >{tr("ui.homeAssistantConnections.copies.link")}</a
                  >
                </p>
                <p>{tr("ui.homeAssistantConnections.copies.thenCheck")}</p>
              {/if}
              {#if result?.of.backup_operation_id === id}
                <p
                  class={result.good ? "text-success" : "text-warning"}
                  data-testid="copy-result"
                >
                  {tr(result.text)}
                </p>
              {/if}
            </div>
          </li>
        {/each}
      </ul>
    {/if}
    {#if !paging && (pages.length || own?.next_cursor)}
      <nav
        class="flex items-center justify-between gap-3"
        aria-labelledby={`${uid}-title`}
      >
        <Button
          variant="secondary"
          disabled={busy || !pages.length}
          onclick={() => void goTo(pages.slice(0, -1))}
          testId="copies-previous">{tr("common.back")}</Button
        >
        <span class="text-muted-foreground" aria-live="polite"
          >{formatNumber(pages.length + 1)}</span
        >
        <Button
          variant="secondary"
          disabled={busy || !own?.next_cursor}
          onclick={() => {
            if (own?.next_cursor) void goTo([...pages, own.next_cursor]);
          }}
          testId="copies-next">{tr("common.next")}</Button
        >
      </nav>
    {/if}
  </section>
{/if}
