<script lang="ts">
  import { onMount } from "svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { homeChangeRefusalText } from "#lib/api/errors.js";
  import { homeChangeStopped } from "#lib/support/plan.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import {
    getAutomaticUpdateHolds,
    releaseAutomaticUpdateHold,
    type AutomaticUpdateHold,
  } from "#lib/api/services.js";

  let { serviceId, name }: { serviceId: string; name: string } = $props();

  let holds = $state<AutomaticUpdateHold[]>([]);
  let pending = $state(false);
  let failed = $state(false);
  /** Why this account may not decide it, in plain words. */
  let refused = $state<string | null>(null);
  let released = $state(false);
  let active = false;

  // The sheet keys this component by service and placement. A late reply or
  // a confirmation left open while switching services cannot act on a new row.
  onMount(() => {
    active = true;
    void refresh();
    return () => {
      active = false;
    };
  });

  async function refresh() {
    pending = true;
    failed = false;
    try {
      const current = await getAutomaticUpdateHolds(serviceId);
      if (active) holds = current;
    } catch {
      if (active) failed = true;
    } finally {
      if (active) pending = false;
    }
  }

  async function allow(hold: AutomaticUpdateHold) {
    if (pending || hold.status === "outcome_unknown") return;
    const target = serviceId;
    if (
      await homeChangeStopped(
        tr("ui.serviceSheet.hold.question", { version: hold.version }),
      )
    )
      return;
    if (!active || target !== serviceId) return;
    pending = true;
    released = false;
    refused = null;
    const accepted = await confirmInApp({
      title: tr("ui.serviceSheet.hold.question", { version: hold.version }),
      message: tr("ui.serviceSheet.hold.scope", { name }),
      confirmText: tr("ui.serviceSheet.hold.release"),
      tone: "warning",
    });
    if (!active || target !== serviceId) return;
    if (!accepted) {
      pending = false;
      return;
    }
    try {
      await releaseAutomaticUpdateHold(target, hold);
    } catch (cause) {
      // A lost response can follow a committed decision. Only offer a fresh
      // read, never automatically post the decision a second time.
      if (active) {
        refused = homeChangeRefusalText(cause);
        failed = !refused;
        pending = false;
      }
      return;
    }
    if (active) {
      released = true;
      holds = holds.filter((item) => item.claim_id !== hold.claim_id);
      await refresh();
    }
  }
</script>

{#if holds.length || failed || released}
  <section
    class="flex flex-col gap-2 border-t border-border/60 pt-3 text-sm"
    aria-busy={pending}
    data-testid="automatic-update-holds"
  >
    <h3 class="text-sm font-medium text-foreground">
      {tr("ui.serviceSheet.hold.title")}
    </h3>
    {#if released}
      <p role="status">{tr("ui.serviceSheet.hold.done")}</p>
    {/if}
    {#if refused}
      <p role="alert">{refused}</p>
    {/if}
    {#if failed}
      <p role="alert">{tr("ui.serviceSheet.hold.error")}</p>
      <div>
        <Button
          size="sm"
          variant="secondary"
          disabled={pending}
          onclick={refresh}>{tr("common.retry")}</Button
        >
      </div>
    {:else}
      {#each holds as hold (hold.claim_id)}
        <div
          class="flex flex-col items-start gap-2 border-t border-border pt-2"
        >
          <p>
            {#if hold.status === "outcome_unknown"}
              {tr("ui.serviceSheet.hold.unknown", { version: hold.version })}
            {:else if hold.status === "rollback_failed"}
              {tr("ui.serviceSheet.hold.failed", { version: hold.version })}
            {:else if hold.status === "not_started"}
              {tr("ui.serviceSheet.hold.notStarted", { version: hold.version })}
            {:else}
              {tr("ui.serviceSheet.hold.restored", { version: hold.version })}
            {/if}
          </p>
          <code
            dir="ltr"
            class="max-w-full break-all text-[11px] text-muted-foreground"
            title={hold.digest}
          >
            {hold.digest.slice(0, 19)}…
          </code>
          {#if hold.status === "rolled_back" || hold.status === "rollback_failed"}
            <Button
              size="sm"
              variant="secondary"
              disabled={pending}
              onclick={() => allow(hold)}
              >{tr("ui.serviceSheet.hold.release")}</Button
            >
          {/if}
        </div>
      {/each}
    {/if}
  </section>
{/if}
