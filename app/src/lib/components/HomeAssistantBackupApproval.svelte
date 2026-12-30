<!--
  Whether kombify may back up this one Home Assistant and try the copy on an
  isolated Container. It is a decision of its own: no connection, takeover or
  restart right includes it. The owner reads and approves exactly the offered
  document; another document, a late answer or an unclear result never counts.
  Withdrawing needs nothing but this connection, so it stays available when the
  approval itself cannot be read.
-->
<script lang="ts">
  import { onMount, tick, untrack } from "svelte";
  import {
    approveBackup,
    BACKUP_RIGHTS,
    backupOfferBlocked,
    backupOfferExpired,
    backupRefusal,
    confirmsBackupApproval,
    readBackupApproval,
    SOURCE_UNCLEAR,
    withdrawBackupApproval,
    type BackupApprovalState,
    type HomeAssistantEntry,
  } from "#lib/adoption/backup-approval.js";
  import { parseApiError } from "#lib/api/errors.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";

  let {
    connection,
    detached,
    disconnecting,
    onDetached,
  }: {
    connection: HomeAssistantEntry;
    /** kombify does not use the connection; nothing can be approved for it. */
    detached: boolean;
    /** The person is being asked whether to disconnect. */
    disconnecting: boolean;
    /** The server says the connection was disconnected elsewhere. */
    onDetached: () => void;
  } = $props();

  const uid = $props.id();
  const STATUS: Record<string, MessageKey> = {
    backup_approval_missing: "ui.homeAssistantConnections.backup.missing",
    backup_approval_superseded: "ui.homeAssistantConnections.backup.superseded",
    backup_approval_withdrawn: "ui.homeAssistantConnections.backup.withdrawn",
  };

  let current = $state<BackupApprovalState | null>(null);
  /** No separate grant exists here, so there is nothing to show. */
  let absent = $state(true);
  let closed = $state(false);
  let withdrawn = $state(false);
  /** An approval was sent and its outcome is not known. */
  let uncertain = $state(false);
  let notice = $state("");
  let reviewing = $state(false);
  let asking = $state(false);
  let agreedTo = $state("");
  let busy = $state(false);
  let now = $state(Date.now());
  let section = $state<HTMLElement>();

  const offer = $derived(current?.approval ?? null);
  const blocked = $derived(
    offer && backupOfferBlocked(offer, connection, current?.reason_code),
  );
  const expired = $derived(offer !== null && backupOfferExpired(offer, now));
  const canApprove = $derived(
    current?.status === "required" && !blocked && !detached && !closed,
  );
  // An unread state may hide a valid approval, so withdrawing stays possible.
  const canWithdraw = $derived(
    !closed && !withdrawn && (current?.status !== "required" || uncertain),
  );
  const time = (value: string) =>
    formatDateTime(new Date(value), {
      dateStyle: "medium",
      timeStyle: "short",
    });

  // Only the latest request may change what is shown.
  let turn = 0;
  const begin = () => {
    busy = true;
    return ++turn;
  };

  async function focusOn(selector: string) {
    await tick();
    section?.querySelector<HTMLElement>(selector)?.focus();
  }

  async function read(keepNotice = false) {
    const mine = begin();
    agreedTo = "";
    if (!keepNotice) notice = "";
    try {
      const next = await readBackupApproval(connection);
      if (mine !== turn) return;
      current = next;
      absent = closed = withdrawn = false;
      now = Date.now();
      if (next.status !== "required") reviewing = uncertain = false;
    } catch (cause) {
      if (mine !== turn) return;
      current = null;
      reviewing = false;
      if (parseApiError(cause).isNotFound && absent) return;
      const refusal = backupRefusal(
        cause,
        "ui.homeAssistantConnections.backup.unread",
      );
      absent = false;
      closed = refusal.closed;
      if (!keepNotice || refusal.closed) notice = refusal.text;
    } finally {
      if (mine === turn) busy = false;
    }
  }

  async function review() {
    // The time to approve starts with reading, and the scope may have changed.
    reviewing = true;
    await read();
    void focusOn(reviewing ? "[data-document]" : "[data-notice]");
  }

  async function approve() {
    const answered = offer;
    now = Date.now();
    if (
      !answered ||
      !canApprove ||
      busy ||
      agreedTo !== answered.digest ||
      backupOfferExpired(answered, now)
    )
      return;
    const mine = begin();
    notice = "";
    agreedTo = "";
    try {
      const answer = await approveBackup(connection, answered);
      if (mine !== turn) return;
      if (confirmsBackupApproval(answer, answered.digest)) {
        current = answer;
        reviewing = uncertain = false;
        busy = false;
      } else {
        uncertain = true;
        notice = tr("ui.homeAssistantConnections.backup.unconfirmed");
        await read(true);
      }
    } catch (cause) {
      if (mine !== turn) return;
      const refusal = backupRefusal(
        cause,
        "ui.homeAssistantConnections.backup.unconfirmed",
      );
      notice = refusal.text;
      uncertain ||= refusal.uncertain;
      if (parseApiError(cause).code === "connection_detached") onDetached();
      if (refusal.closed) {
        // Somebody else decides now: what was offered to this account is gone.
        current = null;
        closed = true;
        reviewing = busy = false;
      } else await read(true);
    }
    void focusOn("[data-notice]");
  }

  async function withdraw() {
    if (busy) return;
    const mine = begin();
    notice = "";
    try {
      const answer = await withdrawBackupApproval(connection);
      if (mine !== turn) return;
      if (answer?.status !== "withdrawn") throw new Error("not confirmed");
      current = null;
      withdrawn = true;
      uncertain = reviewing = asking = false;
    } catch (cause) {
      if (mine !== turn) return;
      const refusal = backupRefusal(
        cause,
        "ui.homeAssistantConnections.backup.withdrawFailed",
      );
      notice = refusal.text;
      if (refusal.closed) {
        current = null;
        closed = true;
        asking = false;
      } else if (current?.status === "required") {
        // An earlier "not allowed" must not stand beside a failed withdrawal.
        current = null;
        reviewing = false;
      }
    } finally {
      if (mine === turn) busy = false;
    }
    void focusOn("[data-notice]");
  }

  // Disconnecting and reconnecting change what can be decided.
  $effect(() => {
    void detached;
    untrack(() => void read());
  });
  onMount(() => {
    const clock = setInterval(() => (now = Date.now()), 1000);
    return () => {
      turn = -1;
      clearInterval(clock);
    };
  });
</script>

{#snippet id(value: string)}
  <dd class="break-all font-mono text-xs" dir="ltr">{value}</dd>
{/snippet}

{#snippet scope(document: BackupApprovalState["approval"])}
  <dl
    class="grid gap-x-4 gap-y-2 sm:grid-cols-[max-content_1fr] [&_dt]:text-muted-foreground"
    data-testid="backup-approval-scope"
  >
    <dt>{tr("ui.services.adoptionConsent.rights")}</dt>
    <dd>
      <ul>
        {#each document.rights as right (right)}<li>
            {BACKUP_RIGHTS[right] ? tr(BACKUP_RIGHTS[right]) : right}
          </li>{/each}
      </ul>
    </dd>
    <dt>{tr("ui.homeAssistantConnections.backup.address")}</dt>
    {@render id(document.address)}
    <dt>{tr("ui.homeAssistantConnections.backup.container")}</dt>
    {#if document.container_id}{@render id(document.container_id)}{:else}<dd>
        {tr("ui.homeAssistantConnections.backup.notNamed")}
      </dd>{/if}
    {#if document.adoption_id}<dt>
        {tr("ui.homeAssistantConnections.backup.takeover")}
      </dt>
      {@render id(document.adoption_id)}{/if}
    <dt>{tr("ui.homeAssistantConnections.backup.agent")}</dt>
    {@render id(document.backup_agent)}
    <dt>{tr("ui.homeAssistantConnections.backup.store")}</dt>
    <dd>
      {tr(
        document.store === "assigned"
          ? "ui.homeAssistantConnections.backup.store.assigned"
          : "ui.homeAssistantConnections.backup.store.stack",
      )}
      <span class="block break-all font-mono text-xs" dir="ltr"
        >{document.store_target}</span
      >
    </dd>
    <dt>{tr("ui.homeAssistantConnections.backup.restoreTarget")}</dt>
    {#if document.restore_target}
      <dd>
        <bdi>{document.restore_target.binding_ref}</bdi>
        <span class="block break-all font-mono text-xs" dir="ltr"
          >{document.restore_target.container_id}</span
        >
      </dd>
    {:else}<dd>
        {tr("ui.homeAssistantConnections.backup.noRestoreTarget")}
      </dd>{/if}
    <dt>{tr("ui.homeAssistantConnections.backup.version")}</dt>
    {@render id(document.digest)}
  </dl>
{/snippet}

{#if !absent}
  <section
    bind:this={section}
    class="space-y-3 border-t border-border pt-3"
    aria-labelledby={`${uid}-title`}
    aria-busy={busy}
    data-testid="backup-approval"
    data-status={withdrawn ? "withdrawn" : (current?.status ?? "unknown")}
  >
    <h3 id={`${uid}-title`} class="font-medium">
      {tr("ui.homeAssistantConnections.backup.title")}
    </h3>
    <div class="space-y-1 outline-none" role="status" tabindex="-1" data-notice>
      {#if notice}<p class="text-warning" data-testid="backup-approval-notice">
          {notice}
        </p>{/if}
      {#if withdrawn}
        <p>{tr("ui.homeAssistantConnections.backup.withdrawn")}</p>
      {:else if current?.status === "given" && offer?.decided_at}
        <p>
          {tr("ui.services.adoptionConsent.givenAt", {
            time: time(offer.decided_at),
          })}
        </p>
      {:else if current?.status === "file_grant"}
        <p>{tr("ui.homeAssistantConnections.backup.fileGrant")}</p>
      {:else if current && current.reason_code !== SOURCE_UNCLEAR}
        <p>
          {tr(
            STATUS[current.reason_code ?? ""] ??
              "ui.homeAssistantConnections.backup.missing",
          )}
        </p>
      {/if}
    </div>

    {#if current?.status === "given" || current?.status === "file_grant"}
      {#if disconnecting || detached}<p
          data-testid="backup-approval-disconnect"
        >
          {tr(
            current.status === "file_grant"
              ? "ui.homeAssistantConnections.backup.fileResumes"
              : "ui.homeAssistantConnections.backup.disconnectEnds",
          )}
        </p>{/if}
      {#if offer}<details>
          <summary class="cursor-pointer text-primary"
            >{tr("ui.homeAssistantConnections.backup.details")}</summary
          >
          <div class="mt-3">{@render scope(offer)}</div>
        </details>{/if}
    {:else if current && blocked}
      <p data-testid="backup-approval-blocked">{tr(blocked)}</p>
      {#if offer}<details>
          <summary class="cursor-pointer text-primary"
            >{tr("ui.homeAssistantConnections.backup.details")}</summary
          >
          <div class="mt-3">{@render scope(offer)}</div>
        </details>{/if}
    {:else if current && detached}
      <p data-testid="backup-approval-reconnect">
        {tr("ui.homeAssistantConnections.backup.reconnectFirst")}
      </p>
    {:else if canApprove && offer && reviewing}
      <div
        class="space-y-3 rounded-lg border border-border p-3 outline-none"
        tabindex="-1"
        data-document={offer.digest}
      >
        {@render scope(offer)}
        <p>{tr("ui.homeAssistantConnections.backup.limits")}</p>
        {#if expired}
          <p class="text-warning" role="status">
            {tr("ui.homeAssistantConnections.backup.expired")}
          </p>
        {:else}
          <p class="text-muted-foreground">
            {tr("ui.homeAssistantConnections.backup.approveBy", {
              time: time(offer.approve_by),
            })}
          </p>
          <label class="flex items-start gap-2">
            <input
              type="checkbox"
              class="mt-1"
              disabled={busy}
              bind:checked={
                () => agreedTo === offer.digest,
                (value) => (agreedTo = value ? offer.digest : "")
              }
              data-testid="backup-approval-agree"
            />
            {tr("ui.services.adoptionConsent.agree")}
          </label>
        {/if}
        <div class="flex flex-wrap gap-2">
          {#if expired}
            <Button
              variant="primary"
              disabled={busy}
              onclick={() => void review()}
              testId="backup-approval-read-again"
              >{tr("ui.homeAssistantConnections.backup.readAgain")}</Button
            >
          {:else}
            <Button
              variant="primary"
              disabled={busy || agreedTo !== offer.digest}
              onclick={() => void approve()}
              testId="backup-approval-approve"
              >{tr("ui.homeAssistantConnections.backup.approve")}</Button
            >
          {/if}
          <Button
            variant="ghost"
            disabled={busy}
            onclick={() => {
              reviewing = false;
              agreedTo = "";
              void focusOn("[data-notice]");
            }}>{tr("common.cancel")}</Button
          >
        </div>
      </div>
    {/if}

    {#if asking && canWithdraw}
      <div class="space-y-2 outline-none" tabindex="-1" data-withdraw>
        <p>{tr("ui.homeAssistantConnections.backup.withdrawEffect")}</p>
        <div class="flex flex-wrap gap-2">
          <Button
            variant="primary"
            disabled={busy}
            onclick={() => void withdraw()}
            testId="backup-approval-withdraw-confirm"
            >{tr("ui.services.adoptionConsent.withdraw")}</Button
          >
          <Button
            variant="ghost"
            disabled={busy}
            onclick={() => {
              asking = false;
              void focusOn("[data-notice]");
            }}>{tr("common.cancel")}</Button
          >
        </div>
      </div>
    {:else}
      <div class="flex flex-wrap gap-2">
        {#if !reviewing && !detached && (withdrawn || canApprove)}
          <Button
            variant="secondary"
            disabled={busy}
            onclick={() => void review()}
            testId="backup-approval-review"
            >{tr("ui.services.adoptionConsent.review")}</Button
          >
        {:else if !current && !withdrawn}
          <Button
            variant="secondary"
            disabled={busy}
            onclick={() => void read()}
            testId="backup-approval-retry"
            >{tr("ui.homeAssistantConnections.backup.readAgain")}</Button
          >
        {/if}
        {#if canWithdraw}
          <Button
            variant="ghost"
            disabled={busy}
            onclick={() => {
              asking = true;
              void focusOn("[data-withdraw]");
            }}
            testId="backup-approval-withdraw"
            >{tr("ui.services.adoptionConsent.withdraw")}</Button
          >
        {/if}
      </div>
    {/if}
  </section>
{/if}
