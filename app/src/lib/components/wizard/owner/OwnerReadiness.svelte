<script lang="ts">
  import { Check, CircleHelp, Circle } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { writeHomelabRecoverySet, type HomelabOwnerActivation } from "#lib/api/homelabIdentity.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { recoveryRefusal } from "#lib/wizard/recovery-refusal.js";
  import OwnerRecoveryDialog from "./OwnerRecoveryDialog.svelte";

  let {
    owner,
    preview = false,
    deploymentId,
    onChanged,
  }: {
    owner: HomelabOwnerActivation;
    preview?: boolean;
    /** Without it the list only reports and offers no recovery action. */
    deploymentId?: string;
    onChanged?: () => void;
  } = $props();

  const recoveryActions = {
    setup: "wizard.identity.recoverySetup",
    write: "wizard.identity.recoveryRenew",
    acknowledge: "wizard.identity.recoveryConfirm",
  } as const;
  let dialog = $state<"setup" | "acknowledge" | null>(null);
  let renewing = $state(false);
  let renewError = $state("");
  async function startRecovery(action: keyof typeof recoveryActions) {
    if (action !== "write") {
      dialog = action;
      return;
    }
    renewing = true;
    renewError = "";
    try {
      await writeHomelabRecoverySet(deploymentId!);
      onChanged?.();
    } catch (cause) {
      renewError = (await recoveryRefusal(cause, tr("wizard.identity.recoveryRenewError"))) ?? "";
    } finally {
      renewing = false;
    }
  }

  const reachText = {
    off: "wizard.identity.reachOff",
    connected: "wizard.identity.reachConnected",
    disconnected: "wizard.identity.reachDisconnected",
    unknown: "wizard.identity.reachUnknown",
  } as const;

  let copied = $state("");
  let failed = $state("");
  async function copyLink(link: string) {
    failed = copied = "";
    try {
      await navigator.clipboard.writeText(link);
      copied = link;
    } catch {
      failed = link;
    }
  }
</script>

{#snippet indicator(ready?: boolean)}
  {#if ready === true}
    <Check size={17} class="shrink-0 text-success" aria-hidden="true" />
  {:else if ready === false}
    <Circle size={15} class="shrink-0" aria-hidden="true" />
  {:else}
    <CircleHelp size={17} class="shrink-0" aria-hidden="true" />
  {/if}
{/snippet}

<ul
  class="my-3 grid gap-2 text-sm text-muted-foreground"
  data-testid="owner-readiness"
>
  <li class="flex items-center gap-2">
    {@render indicator(owner.recovery_ready)}
    {tr(
      owner.recovery_ready === true
        ? "wizard.identity.recoveryReady"
        : owner.recovery_ready === false
          ? "wizard.identity.recoveryMissing"
          : "wizard.identity.recoveryUnknown",
    )}
    {#if owner.recovery_ready && owner.recovery && !owner.recovery.off_server_copy}
      {tr("wizard.identity.recoveryOnlyHere")}
    {/if}
  </li>
  {#if owner.recovery?.action && deploymentId}
    {@const action = owner.recovery.action}
    <li class="ps-6">
      <Button size="sm" disabled={renewing || preview} onclick={() => startRecovery(action)} testId="owner-recovery-action">
        {tr(recoveryActions[action])}
      </Button>
      {#if renewError}<p class="mt-2 text-destructive" role="alert">{renewError}</p>{/if}
    </li>
  {/if}
  <li class="flex items-center gap-2">
    {@render indicator(owner.owner_device_ready)}
    {#if owner.owner_device_ready === false && owner.hub_url && !preview}
      <!-- The step is named "in the Hub": the sentence opens the Hub. -->
      <a
        class="font-medium underline"
        href={owner.hub_url}
        target="_blank"
        rel="noopener noreferrer"
        data-testid="owner-device-hub-link">{tr("wizard.identity.deviceMissing")}</a
      >
    {:else}
      {tr(
        owner.owner_device_ready === true
          ? "wizard.identity.deviceReady"
          : owner.owner_device_ready === false
            ? "wizard.identity.deviceMissing"
            : "wizard.identity.deviceUnknown",
      )}
    {/if}
  </li>
  {#if owner.remote_reach}
    <li class="flex items-center gap-2">
      {@render indicator(
        owner.remote_reach === "unknown"
          ? undefined
          : owner.remote_reach !== "disconnected",
      )}
      {tr(reachText[owner.remote_reach])}
    </li>
  {/if}
</ul>

{#if dialog && deploymentId}
  <OwnerRecoveryDialog
    {deploymentId}
    origin={owner.origin}
    action={dialog}
    onClose={() => (dialog = null)}
    onConfirmed={() => {
      dialog = null;
      onChanged?.();
    }}
  />
{/if}

{#if owner.status === "active" && owner.hub_url && owner.companion_link && owner.owner_key_fingerprint}
  {@const link = owner.companion_link}
  <div class="my-3 grid gap-2 text-sm" data-testid="owner-device-setup">
    <div class="flex flex-wrap items-center gap-3">
      <a class="font-medium underline" href={preview ? undefined : owner.hub_url} aria-disabled={preview} target="_blank" rel="noopener noreferrer">{tr("wizard.identity.openHub")}</a>
      <button type="button" class="rounded-lg border px-3 py-2 font-medium" disabled={preview} onclick={() => copyLink(link)}>
        {tr(copied === link ? "wizard.identity.copied" : "wizard.identity.copyCompanion")}
      </button>
    </div>
    <p class="text-muted-foreground">{tr("wizard.identity.companionHelp")}</p>
    <code class="break-all text-xs" dir="ltr">{owner.owner_key_fingerprint}</code>
    {#if failed === link}
      <p role="alert">{tr("wizard.identity.copyError")}</p>
      <textarea aria-label={tr("wizard.identity.copyCompanion")} readonly rows="3" dir="ltr" class="w-full break-all" value={link} onfocus={(event)=>event.currentTarget.select()}></textarea>
    {/if}
  </div>
{/if}
