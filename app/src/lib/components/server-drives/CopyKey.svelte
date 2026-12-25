<script lang="ts">
  import { untrack } from "svelte";
  import { Copy, KeyRound } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import OwnerRecoveryDialog from "#lib/components/wizard/owner/OwnerRecoveryDialog.svelte";
  import { formatDateTime, isMessageKey, tr } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import { ownTabHref } from "#lib/embedded-navigation.js";
  import {
    getCurrentHomelabIdentity,
    writeHomelabRecoverySet,
    type HomelabOwnerActivation,
  } from "#lib/api/homelabIdentity.js";
  import { recoveryRefusal } from "#lib/wizard/recovery-refusal.js";
  import {
    changeCopyKey,
    createCopyAccess,
    endCopyAccess,
    getCopyKey,
    type CopyKey,
    type CopyKeyHolder,
  } from "#lib/api/copyKey.js";

  /**
   * Who can open the backup in another location: kombify, which then brings a
   * lost homelab back, or the owner alone. A homelab without such a backup
   * shows nothing. `lost` is the part a lost server leaves to an owner who
   * holds the key alone: their own way back, inside the card that reports it.
   * With a server that is gone and not only silent, it is the one way on.
   */
  let {
    stackId,
    serverId = "",
    cloud = false,
    refreshKey = 0,
    lost = false,
  }: {
    stackId: string;
    serverId?: string;
    cloud?: boolean;
    refreshKey?: number;
    lost?: false | "silent" | "gone";
  } = $props();

  const accessFile = "kombify-backup-access.json";
  const restoreCommand = `stackkit backup target restore --owner-approve --key-file recovery.key < ${accessFile} && stackkit generate && stackkit apply`;
  const openKeyCommand = `stackkit backup target open-key --key-file recovery.key --owner-approve < ${accessFile}`;
  const cloudRestoreCommand = `stackkit backup target restore --owner-approve < ${accessFile} && stackkit generate && stackkit apply`;
  // The server confirmed neither that the recovery key is there nor that it is
  // missing: the choice stays open, and the change itself asks again.
  let owner = $state<HomelabOwnerActivation | null>(null);
  let view = $state<CopyKey | null>(null);
  let busy = $state<"change" | "access" | "end" | "recovery" | "">("");
  let error = $state("");
  /** The refused step needs a sign-in this window cannot take. */
  let ownTab = $state(false);
  let downloaded = $state(false);
  let copied = $state<"" | "open" | "restore">("");
  let openCommandEl = $state<HTMLElement | null>(null);
  let command = $state<HTMLElement | null>(null);
  let recoveryDialog = $state<"setup" | "acknowledge" | null>(null);
  let request = 0;
  /** Counts the homelabs shown: an answer for an earlier one is dropped. */
  let shown = 0;

  const holder = $derived(view?.holder ?? "kombify");
  const included = $derived(
    view !== null &&
      (view.own_access ||
        view.earlier !== undefined ||
        (!lost &&
          view.reason_code !== "copy_not_included" &&
          view.reason_code !== "own_hardware")),
  );
  const askRecovery = $derived(
    view?.holder === "kombify" && view.can_change && !view.change,
  );
  // Under the owner's key the page names the recovery key that opens the backup.
  const askFormerKey = $derived(
    view !== null &&
      !lost &&
      view.reason_code !== "own_hardware" &&
      (view.holder === "owner" || view.change?.holder === "owner"),
  );
  const recoveryMissing = $derived(
    askRecovery &&
      owner !== null &&
      (owner.recovery_ready === false ||
        owner.recovery?.acknowledged === false),
  );
  /** The file is the way on where the server is gone, else one of several. */
  const fileVariant = $derived(
    !lost
      ? "ghost"
      : lost === "gone" && !view?.own_access_until
        ? "primary"
        : "secondary",
  );
  const recoveryActions = {
    setup: "wizard.identity.recoverySetup",
    write: "wizard.identity.recoveryRenew",
    acknowledge: "wizard.identity.recoveryConfirm",
  } as const;

  $effect(() => {
    const stack = stackId;
    const server = serverId;
    void refreshKey;
    untrack(() => {
      view = null;
      owner = null;
      busy = error = "";
      ownTab = downloaded = false;
      copied = "";
      if (stack) void load(stack, server);
    });
    return () => {
      request++;
      shown++;
    };
  });

  async function load(stack: string, server = serverId) {
    const current = ++request;
    try {
      const next = await getCopyKey(stack, server);
      if (current !== request) return;
      view = next;
    } catch {
      // No such backup here, or not this person's homelab: nothing to decide.
      return;
    }
    if (!askRecovery && !askFormerKey) return;
    const status = await getCurrentHomelabIdentity(stack).catch(() => null);
    if (current === request) owner = status?.owner ?? null;
  }

  function when(value?: string): string {
    return value && Number.isFinite(Date.parse(value))
      ? formatDateTime(value)
      : "";
  }

  function reason(code: string | undefined): string {
    const key = `copyKey.reason.${code}`;
    return tr(isMessageKey(key) ? key : "copyKey.reason.other");
  }

  // A refusal, or null while the page leaves for the fresh sign-in.
  async function refusal(cause: unknown, fallback = ""): Promise<string> {
    const details = parseApiError(cause).details as
      { reason_code?: string } | null | undefined;
    const code = details?.reason_code;
    const text = await recoveryRefusal(cause, fallback || reason(code));
    ownTab = text !== null && code?.endsWith("_step_up_required") === true;
    return text ?? "";
  }

  async function choose(next: CopyKeyHolder) {
    const undo = view?.change !== undefined;
    if (
      !undo &&
      !(await confirmInApp({
        title: tr(`copyKey.confirm.${next}.title`),
        message: tr(`copyKey.confirm.${next}.message`),
        confirmText: tr(`copyKey.choose.${next}`),
        tone: next === "owner" ? "warning" : "primary",
      }))
    )
      return;
    const stack = stackId;
    const here = shown;
    busy = "change";
    error = "";
    ownTab = downloaded = false;
    try {
      const changed = await changeCopyKey(stack, next);
      if (here === shown) view = changed;
    } catch (cause) {
      if (here !== shown) return;
      const text = await refusal(cause);
      if (here !== shown) return;
      await load(stack);
      if (here === shown) error = text;
    } finally {
      if (here === shown) busy = "";
    }
  }

  async function download(earlier: boolean) {
    const stack = stackId;
    const server = serverId;
    const here = shown;
    busy = "access";
    error = "";
    ownTab = downloaded = false;
    copied = "";
    try {
      const access = await createCopyAccess(stack, earlier, server);
      // The file is of no use without the command shown next to it.
      if (here !== shown) return;
      const url = URL.createObjectURL(
        new Blob([`${JSON.stringify(access.target, null, 2)}\n`], {
          type: "application/json",
        }),
      );
      const link = document.createElement("a");
      link.href = url;
      link.download = accessFile;
      link.click();
      URL.revokeObjectURL(url);
      downloaded = true;
      if (view) view.own_access_until = access.expires_at;
    } catch (cause) {
      if (here !== shown) return;
      const text = await refusal(cause);
      if (here !== shown) return;
      await load(stack, server);
      if (here === shown) error = text;
    } finally {
      if (here === shown) busy = "";
    }
  }

  async function endAccess() {
    const stack = stackId;
    const server = serverId;
    const here = shown;
    busy = "end";
    error = "";
    ownTab = downloaded = false;
    try {
      const ended = await endCopyAccess(stack, server);
      if (here === shown) view = ended;
    } catch (cause) {
      if (here !== shown) return;
      const text = await refusal(cause);
      if (here === shown) error = text;
    } finally {
      if (here === shown) busy = "";
    }
  }

  async function copyCommand(which: "open" | "restore") {
    const text =
      which === "open"
        ? openKeyCommand
        : cloud
          ? cloudRestoreCommand
          : restoreCommand;
    const target = which === "open" ? openCommandEl : command;
    error = "";
    try {
      await navigator.clipboard.writeText(text);
      copied = which;
    } catch {
      // Without https, as in the home network, there is no clipboard API. The
      // command is selected, so that it can also be copied by hand.
      const selection = getSelection();
      if (target && selection) selection.selectAllChildren(target);
      copied = document.execCommand("copy") ? which : "";
      if (!copied) error = tr("connect.copyFailed");
    }
  }

  async function prepareRecovery(action: keyof typeof recoveryActions) {
    if (action !== "write") {
      recoveryDialog = action;
      return;
    }
    const here = shown;
    busy = "recovery";
    error = "";
    ownTab = false;
    try {
      await writeHomelabRecoverySet(stackId);
      if (here === shown) await load(stackId);
    } catch (cause) {
      if (here !== shown) return;
      const text = await refusal(
        cause,
        tr("wizard.identity.recoveryRenewError"),
      );
      if (here === shown) error = text;
    } finally {
      if (here === shown) busy = "";
    }
  }
</script>

{#if view && included}
  <section
    data-kx={lost ? undefined : "plate"}
    class={lost ? "mt-4 border-t border-border/60 pt-4" : "mb-6 p-5"}
    data-testid="copy-key"
    data-holder={holder}
    aria-busy={busy !== ""}
    aria-labelledby={lost ? undefined : "copy-key-title"}
  >
    {#if !lost}
      <div class="flex items-center gap-2">
        <KeyRound class="h-5 w-5 text-primary" />
        <h2 id="copy-key-title" class="text-lg font-semibold">
          {tr("copyKey.title")}
        </h2>
      </div>

      <p class="mt-2 text-sm" role="status">
        {#if view.change}
          {tr(`copyKey.changing.${view.change.holder}`)}
        {:else}
          {tr(`copyKey.holder.${holder}`)}
        {/if}
      </p>
      {#if view.former_copies_remain}
        <p class="mt-1 text-sm">{tr("copyKey.former")}</p>
      {/if}
      {#if view.change?.problem_code}
        <p class="mt-1 text-sm text-warning">
          {tr(
            view.change.problem_code === "stackkits_too_old"
              ? "copyKey.reason.stackkits_too_old"
              : "copyKey.failed",
          )}
        </p>
      {/if}
    {/if}
    {#if when(view.copy_at)}
      <p class="mt-1 text-xs text-muted-foreground">
        {tr("copyKey.last", { when: when(view.copy_at) })}
      </p>
    {/if}
    {#if !lost && view.change && !view.change.running && when(view.change.next_copy_at)}
      <p class="mt-1 text-xs text-muted-foreground">
        {tr("copyKey.next", { when: when(view.change.next_copy_at) })}
      </p>
    {/if}

    {#if askFormerKey && owner?.recovery?.copies_need_former_key}
      <p class="mt-3 text-sm text-warning" data-testid="copy-key-former-key">
        {tr("copyKey.formerKey")}
      </p>
    {/if}
    {#if view.own_access || lost}
      <p class="mt-3 text-sm text-muted-foreground">
        {tr(cloud ? "copyKey.selfCloud" : "copyKey.self")}
        {tr("copyKey.alone")}
      </p>
    {/if}
    {#if when(view.own_access_until)}
      <p class="mt-1 text-xs text-muted-foreground" role="status">
        {tr("copyKey.accessActive", { when: when(view.own_access_until) })}
      </p>
    {/if}
    {#if recoveryMissing}
      <p class="mt-3 text-sm">{tr("copyKey.reason.recovery_not_ready")}</p>
    {:else if !lost && !view.can_change && view.reason_code !== "own_hardware"}
      <p class="mt-3 text-sm">{reason(view.reason_code)}</p>
    {/if}

    {#if !lost || view.own_access || view.own_access_until}
      <div class="mt-3 flex flex-wrap gap-2">
        {#if lost}
          <!-- Who holds the key changes only with a server that answers. -->
        {:else if view.change}
          <Button
            size="sm"
            disabled={busy !== "" || !view.can_change}
            onclick={() => choose(holder)}
            testId="copy-key-undo">{tr("copyKey.undo")}</Button
          >
        {:else if recoveryMissing}
          {@const action = owner?.recovery?.action}
          {#if action}
            <Button
              size="sm"
              disabled={busy !== ""}
              onclick={() => prepareRecovery(action)}
              testId="copy-key-recovery">{tr(recoveryActions[action])}</Button
            >
          {/if}
        {:else if view.reason_code !== "own_hardware"}
          {@const next = holder === "owner" ? "kombify" : "owner"}
          <Button
            size="sm"
            disabled={busy !== "" || !view.can_change}
            onclick={() => choose(next)}
            testId="copy-key-change">{tr(`copyKey.choose.${next}`)}</Button
          >
        {/if}
        {#if view.own_access}
          <Button
            variant={fileVariant}
            size="sm"
            disabled={busy !== ""}
            onclick={() => download(false)}
            testId="copy-key-access"
            >{tr(
              view.own_access_until ? "copyKey.accessNew" : "copyKey.access",
            )}</Button
          >
        {/if}
        {#if view.own_access_until}
          <Button
            variant="ghost"
            size="sm"
            disabled={busy !== ""}
            onclick={endAccess}
            testId="copy-key-access-end">{tr("copyKey.accessEnd")}</Button
          >
        {/if}
      </div>
    {/if}

    {#if busy !== "" && busy !== "end"}
      <p class="mt-3 text-sm" role="status">{tr("copyKey.working")}</p>
    {/if}
    {#if view.earlier}
      <div class="mt-4 border-t pt-4" data-testid="copy-key-earlier">
        <p class="text-sm">
          {tr("copyKey.earlier", { when: when(view.earlier.kept_until) })}
        </p>
        {#if when(view.earlier.copy_at)}
          <p class="mt-1 text-xs text-muted-foreground">
            {tr("copyKey.last", { when: when(view.earlier.copy_at) })}
          </p>
        {/if}
        <Button
          class="mt-2"
          variant={view.own_access ? "ghost" : fileVariant}
          size="sm"
          disabled={busy !== ""}
          onclick={() => download(true)}
          testId="copy-key-earlier-access">{tr("copyKey.earlierAccess")}</Button
        >
      </div>
    {/if}
    {#if downloaded}
      <div class="mt-3 text-sm" data-testid="copy-key-access-use">
        {#if cloud}
          <p role="status">{tr("copyKey.accessUseCloudOpen")}</p>
          <pre
            dir="ltr"
            class="mt-2 whitespace-pre-wrap break-words rounded-md bg-muted p-3 text-xs"><code
              bind:this={openCommandEl}>{openKeyCommand}</code
            ></pre>
          <Button
            class="mt-2"
            size="sm"
            onclick={() => copyCommand("open")}
            testId="copy-key-open-command"
            ><Copy class="h-4 w-4" aria-hidden="true" />
            {tr(
              copied === "open"
                ? "settings.agents.copied"
                : "connect.copyCommand",
            )}</Button
          >
          <p class="mt-3">{tr("copyKey.accessUseCloudRestore")}</p>
          <pre
            dir="ltr"
            class="mt-2 whitespace-pre-wrap break-words rounded-md bg-muted p-3 text-xs"><code
              bind:this={command}>{cloudRestoreCommand}</code
            ></pre>
          <Button
            class="mt-2"
            size="sm"
            onclick={() => copyCommand("restore")}
            testId="copy-key-command"
            ><Copy class="h-4 w-4" aria-hidden="true" />
            {tr(
              copied === "restore"
                ? "settings.agents.copied"
                : "connect.copyCommand",
            )}</Button
          >
        {:else}
          <p role="status">{tr("copyKey.accessUse")}</p>
          <pre
            dir="ltr"
            class="mt-2 whitespace-pre-wrap break-words rounded-md bg-muted p-3 text-xs"><code
              bind:this={command}>{restoreCommand}</code
            ></pre>
          <Button
            class="mt-2"
            size="sm"
            onclick={() => copyCommand("restore")}
            testId="copy-key-command"
            ><Copy class="h-4 w-4" aria-hidden="true" />
            {tr(
              copied === "restore"
                ? "settings.agents.copied"
                : "connect.copyCommand",
            )}</Button
          >
        {/if}
      </div>
    {/if}
    {#if error}
      <p class="mt-3 text-sm text-destructive" role="alert">{error}</p>
      {#if ownTab}
        <a
          class="mt-2 inline-block text-sm font-medium text-primary underline-offset-4 hover:underline"
          href={ownTabHref(lost ? stackId : "")}
          target="_blank"
          rel="noopener">{tr("homeRestore.ownTab")}</a
        >
      {/if}
    {/if}
  </section>
{/if}

{#if recoveryDialog}
  <OwnerRecoveryDialog
    deploymentId={stackId}
    origin={owner?.origin}
    action={recoveryDialog}
    onClose={() => (recoveryDialog = null)}
    onConfirmed={() => {
      recoveryDialog = null;
      void load(stackId);
    }}
  />
{/if}
