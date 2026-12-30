<script lang="ts">
  import type { Snippet } from "svelte";
  import {
    Check,
    ChevronRight,
    Circle,
    KeyRound,
    LoaderCircle,
    MonitorSmartphone,
    TriangleAlert,
    Users,
    Vault,
  } from "@lucide/svelte";
  import type { HomeRestore } from "#lib/api/homeRestore.js";
  import { cloudVaultHref } from "#lib/cloud-links.js";
  import { ownTabHref } from "#lib/embedded-navigation.js";
  import CopyKey from "#lib/components/server-drives/CopyKey.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    formatRestoreAppName,
    HOME_RESTORE_STEPS,
    type HomeRestoreNotice,
    type HomeRestoreState,
  } from "./home-restore-helpers.js";

  interface Props {
    stackId: string;
    mode: HomeRestoreState;
    view: HomeRestore | null;
    reason: string;
    step: number;
    stopped: boolean;
    needsHelp: boolean;
    notice: HomeRestoreNotice | null;
    missing: { app: string; reason?: string }[];
    technical: string;
    failureHelp?: Snippet;
  }

  let {
    stackId,
    mode,
    view,
    reason,
    step,
    stopped,
    needsHelp,
    notice,
    missing,
    technical,
    failureHelp,
  }: Props = $props();

  const run = $derived(view?.restore);
</script>

{#snippet todo(Icon: typeof Check, text: string, href = "", external = false)}
  <li>
    <svelte:element
      this={href ? "a" : "div"}
      class="flex items-center gap-3 py-2.5 text-sm text-foreground {href
        ? 'transition-colors hover:text-primary'
        : ''}"
      {...href ? { href } : {}}
      {...external ? { target: "_blank", rel: "noopener" } : {}}
    >
      <Icon class="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
      <span class="min-w-0 flex-1">{text}</span>
      {#if href}
        <ChevronRight
          class="size-4 shrink-0 text-muted-foreground rtl:rotate-180"
          aria-hidden="true"
        />
      {/if}
    </svelte:element>
  </li>
{/snippet}

{#if mode === "running"}
  <ol
    class="mt-4 grid gap-2.5 sm:grid-cols-4 sm:gap-4"
    data-testid="home-restore-steps"
  >
    {#each HOME_RESTORE_STEPS as id, index (id)}
      {@const state =
        index < step
          ? "done"
          : index > step
            ? "ahead"
            : stopped
              ? "stopped"
              : "now"}
      <li
        class="flex items-center gap-2 text-sm sm:border-t-2 sm:pt-2.5 {state ===
        'done'
          ? 'text-foreground sm:border-primary'
          : state === 'now'
            ? 'font-medium text-foreground sm:border-primary/50'
            : state === 'stopped'
              ? 'font-medium text-foreground sm:border-destructive'
              : 'text-muted-foreground sm:border-border'}"
        aria-current={index === step ? "step" : undefined}
        data-state={state}
      >
        {#if state === "done"}
          <Check class="size-4 shrink-0 text-primary" aria-hidden="true" />
        {:else if state === "now"}
          <LoaderCircle
            class="size-4 shrink-0 text-primary motion-safe:animate-spin"
            aria-hidden="true"
          />
        {:else if state === "stopped"}
          <TriangleAlert
            class="size-4 shrink-0 text-destructive"
            aria-hidden="true"
          />
        {:else}
          <Circle class="size-4 shrink-0 opacity-50" aria-hidden="true" />
        {/if}
        <span class="min-w-0">{tr(`homeRestore.step.${id}`)}</span>
      </li>
    {/each}
  </ol>
{/if}

<!-- kombify cannot open this backup; the owner can, without the server. -->
{#if mode === "refused" && reason === "owner_holds_key"}
  <CopyKey {stackId} lost={view?.restart ? "silent" : "gone"} />
{/if}

{#if needsHelp && run?.last_error && failureHelp}
  <div class="mt-4">{@render failureHelp()}</div>
{/if}

{#if notice?.ownTab && mode === "running"}
  <a
    class="mt-2 inline-block text-sm font-medium text-primary underline-offset-4 hover:underline"
    href={ownTabHref(stackId)}
    target="_blank"
    rel="noopener">{tr("homeRestore.ownTab")}</a
  >
{/if}

{#if mode === "done"}
  <ul class="mt-3 divide-y divide-border/60 border-t border-border/60">
    {#each missing as item (item.app)}
      {@render todo(
        TriangleAlert,
        tr("homeRestore.done.missing", {
          app: formatRestoreAppName(item.app),
        }),
      )}
    {/each}
    {@render todo(MonitorSmartphone, tr("homeRestore.done.devices"))}
    {#if (run?.result?.people_suspended ?? 0) > 0}
      {@render todo(Users, tr("homeRestore.done.people"), "/actors")}
    {/if}
    {@render todo(
      KeyRound,
      tr("homeRestore.done.recovery"),
      `/settings?tab=homelab&kit_deployment_id=${encodeURIComponent(stackId)}`,
    )}
    {#if (run?.result?.deliver_again ?? 0) > 0}
      {@render todo(
        Vault,
        tr("homeRestore.done.vault"),
        cloudVaultHref(),
        true,
      )}
    {/if}
  </ul>
{/if}

{#if technical}
  <details class="mt-3 text-xs text-muted-foreground">
    <summary class="cursor-pointer select-none">
      {tr("errorCallout.details")}
    </summary>
    <p class="mt-1 break-words font-mono" dir="ltr">{technical}</p>
  </details>
{/if}
