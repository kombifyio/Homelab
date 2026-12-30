<script lang="ts">
  import { onMount } from "svelte";
  import { Download, RefreshCw } from "@lucide/svelte";
  import {
    checkClientUpdate,
    inClientShell,
    restartToUpdate,
    watchClientUpdate,
  } from "#lib/client/shell-bridge.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { toast } from "#lib/stores/toast.js";

  // The Windows client's update: "Restart to update" while one waits, a short note after it applied.
  let updateReady = $state(false);
  let updateVersion = $state("");
  let checkingUpdate = $state(false);
  let restartingClient = $state(false);
  // The check and restart controls exist only inside the Windows client's shell.
  const inShell = inClientShell();

  async function checkForUpdate() {
    if (checkingUpdate || restartingClient) return;
    checkingUpdate = true;
    const answer = await checkClientUpdate();
    checkingUpdate = false;
    if (answer.result === "ready") {
      updateReady = true;
      updateVersion = answer.version;
    } else if (answer.result === "none") {
      toast.success(tr("clientUpdate.upToDate"));
    } else if (answer.result === "error") {
      toast.error(tr("clientUpdate.checkFailed"));
    }
  }

  onMount(() => {
    const stopClientUpdate = watchClientUpdate((update) => {
      updateReady = update.state === "ready";
      if (update.state === "ready") updateVersion = update.version;
      if (update.state === "updated") {
        toast.success(tr("clientUpdate.updated", { version: update.version }));
      }
    });
    return () => {
      stopClientUpdate();
    };
  });
</script>

{#if inShell}
  <!-- Small actions at the window's top edge, never a notice above the page. The check stays first and
       in place in every state (idle, an update waiting, after a check); only a restart disables it.
       Every shell reserves the strip they sit in (`client-actions-frame`), so no header or page
       control ever lies under them, at any width or direction. -->
  <div class="fixed end-3 top-1 z-50 flex items-center gap-2">
    <Button
      variant="ghost"
      size="sm"
      testId="client-update-check"
      ariaLabel={tr("clientUpdate.check")}
      disabled={restartingClient}
      onclick={checkForUpdate}
    >
      <RefreshCw
        class={`size-4 ${checkingUpdate ? "animate-spin" : ""}`}
        aria-hidden="true"
      />
    </Button>
    {#if updateReady}
      <Button
        variant="primary"
        size="sm"
        class="gap-1.5"
        testId="client-update-restart"
        disabled={restartingClient}
        onclick={() => {
          restartingClient = restartToUpdate();
        }}
      >
        <Download class="size-4" aria-hidden="true" />
        {tr("clientUpdate.restart", { version: updateVersion })}
      </Button>
    {/if}
  </div>
{/if}
