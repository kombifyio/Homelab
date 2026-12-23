<script lang="ts">
  import { onDestroy } from "svelte";
  import { Download } from "@lucide/svelte";
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    acknowledgeHomelabRecovery,
    setupHomelabRecovery,
  } from "#lib/api/homelabIdentity.js";
  import {
    canOpenRecoveryEnvelope,
    createRecoveryEnvelopeKey,
    type RecoverySecrets,
  } from "#lib/wizard/recovery-envelope.js";
  import { recoveryRefusal } from "#lib/wizard/recovery-refusal.js";

  /**
   * `setup` shows a new recovery key and code once and asks for one group of
   * the code. `acknowledge` confirms a recovery that was set up on the server.
   * The secrets stay in this component and end with it.
   */
  let {
    deploymentId,
    origin,
    action,
    onClose,
    onConfirmed,
  }: {
    deploymentId: string;
    origin?: string;
    action: "setup" | "acknowledge";
    onClose: () => void;
    onConfirmed: () => void;
  } = $props();

  const secure = canOpenRecoveryEnvelope();
  let step = $state<"start" | "show" | "confirm">("start");
  let secrets = $state<RecoverySecrets | null>(null);
  let setupId = "";
  let busy = $state(false);
  let error = $state("");
  let leaving = $state(false);
  let typed = $state("");
  let group = $state(0);
  let destroyed = false;

  async function create() {
    busy = true;
    error = "";
    try {
      const key = await createRecoveryEnvelopeKey();
      const envelope = await setupHomelabRecovery(
        deploymentId,
        key.publicKey,
        key.attemptId,
      );
      const opened = await key.open(envelope);
      if (destroyed) return;
      secrets = opened;
      setupId = envelope.setup_id;
      group = Math.floor(Math.random() * opened.recoveryCode.split("-").length);
      step = "show";
    } catch (cause) {
      error = (await recoveryRefusal(cause, tr("wizard.identity.recoverySetupError"))) ?? "";
    } finally {
      busy = false;
    }
  }

  async function confirm(event?: SubmitEvent) {
    event?.preventDefault();
    if (
      secrets &&
      typed.trim().toUpperCase() !== secrets.recoveryCode.split("-")[group]
    ) {
      error = tr("wizard.identity.recoveryGroupWrong");
      return;
    }
    busy = true;
    error = "";
    try {
      await acknowledgeHomelabRecovery(
        deploymentId,
        secrets ? { setupId, confirmation: secrets.confirmation } : undefined,
      );
      if (!destroyed) onConfirmed();
    } catch (cause) {
      error = (await recoveryRefusal(cause, tr("wizard.identity.recoveryConfirmError"))) ?? "";
    } finally {
      busy = false;
    }
  }

  function download() {
    if (!secrets) return;
    const text = [
      origin ?? "",
      "",
      tr("wizard.identity.recoveryCode"),
      secrets.recoveryCode,
      tr("wizard.identity.recoveryCodeUse"),
      "",
      tr("wizard.identity.recoveryKey"),
      secrets.recoveryKey,
      tr("wizard.identity.recoveryKeyUse"),
      "",
    ].join("\n");
    const url = URL.createObjectURL(
      new Blob([text], { type: "text/plain;charset=utf-8" }),
    );
    const link = document.createElement("a");
    link.href = url;
    link.download = "homelab-recovery.txt";
    link.click();
    URL.revokeObjectURL(url);
  }

  // The first Escape or backdrop click only warns while unconfirmed secrets
  // are on screen: closing voids them.
  function close() {
    if (busy) return;
    if (secrets && !leaving) {
      leaving = true;
      return;
    }
    onClose();
  }

  onDestroy(() => {
    destroyed = true;
    secrets = null;
  });
</script>

<Modal
  title={tr(
    action === "setup"
      ? "wizard.identity.recoverySetup"
      : "wizard.identity.recoveryConfirm",
  )}
  onClose={close}
  testId="owner-recovery-dialog"
>
  <div class="space-y-4 text-sm">
    {#if action === "acknowledge"}
      <p>{tr("wizard.identity.recoveryConfirmExisting")}</p>
    {:else if !secure}
      <p role="alert">{tr("wizard.identity.recoveryNeedsHttps")}</p>
    {:else if step === "start"}
      <p>{tr("wizard.identity.recoveryIntro")}</p>
      {#if busy}<p role="status">{tr("wizard.identity.recoveryCreating")}</p>{/if}
    {:else if step === "show" && secrets}
      <dl class="grid gap-1">
        <dt class="font-semibold">{tr("wizard.identity.recoveryCode")}</dt>
        <dd><code class="block break-words text-base" dir="ltr" data-testid="recovery-code">{secrets.recoveryCode}</code></dd>
        <dd class="text-muted-foreground">{tr("wizard.identity.recoveryCodeUse")}</dd>
        <dt class="mt-3 font-semibold">{tr("wizard.identity.recoveryKey")}</dt>
        <dd><code class="block break-all text-base" dir="ltr" data-testid="recovery-key">{secrets.recoveryKey}</code></dd>
        <dd class="text-muted-foreground">{tr("wizard.identity.recoveryKeyUse")}</dd>
      </dl>
      <div>
        <Button onclick={download} testId="recovery-download">
          <Download size={16} aria-hidden="true" />{tr("wizard.identity.recoveryDownload")}
        </Button>
      </div>
    {:else}
      <form id="recovery-confirm" class="grid gap-2" onsubmit={confirm}>
        <label for="recovery-group">{tr("wizard.identity.recoveryGroup", { number: group + 1 })}</label>
        <input
          id="recovery-group"
          bind:value={typed}
          data-autofocus
          dir="ltr"
          autocomplete="off"
          autocapitalize="characters"
          spellcheck="false"
          maxlength="4"
          class="w-32 rounded-lg border border-border bg-input px-3 py-2 font-mono uppercase"
          aria-describedby={error ? "recovery-error" : undefined}
        />
      </form>
    {/if}
    {#if leaving}<p role="alert">{tr("wizard.identity.recoveryLeaving")}</p>{/if}
    {#if error}<p id="recovery-error" class="text-destructive" role="alert">{error}</p>{/if}
  </div>
  {#snippet footer()}
    {#if step === "confirm"}
      <Button disabled={busy} onclick={() => { step = "show"; typed = error = ""; }}>{tr("wizard.identity.recoveryBack")}</Button>
      <Button variant="primary" disabled={busy || !typed.trim()} onclick={() => confirm()} testId="recovery-confirm">{tr("wizard.identity.recoveryConfirm")}</Button>
    {:else}
      <Button disabled={busy} onclick={close}>{tr("ui.importExportModal.cancel")}</Button>
      {#if action === "acknowledge"}
        <Button variant="primary" disabled={busy} onclick={() => confirm()} testId="recovery-confirm">{tr("wizard.identity.recoveryConfirm")}</Button>
      {:else if secrets}
        <Button variant="primary" onclick={() => { step = "confirm"; leaving = false; }} testId="recovery-stored">{tr("wizard.identity.recoveryStored")}</Button>
      {:else if secure}
        <Button variant="primary" disabled={busy} onclick={create} testId="recovery-create">{tr("wizard.identity.recoveryCreate")}</Button>
      {/if}
    {/if}
  {/snippet}
</Modal>
