<script lang="ts">
  import {
    ArrowRight,
    Check,
    KeyRound,
    Minus,
    ServerOff,
  } from "@lucide/svelte";
  import { ownTabHref } from "#lib/embedded-navigation.js";
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { planHref } from "#lib/support/plan.js";
  import {
    formatRestoreMoment,
    PLAN_REASONS,
    type HomeRestoreItem,
    type HomeRestoreNotice,
  } from "./home-restore-helpers.js";

  interface Props {
    stackId: string;
    copyAt: string;
    starting: boolean;
    notice: HomeRestoreNotice | null;
    comesBack: HomeRestoreItem[];
    lost: HomeRestoreItem[];
    afterwards: HomeRestoreItem[];
    onClose: () => void;
    onConfirm: () => void;
  }

  let {
    stackId,
    copyAt,
    starting,
    notice,
    comesBack,
    lost,
    afterwards,
    onClose,
    onConfirm,
  }: Props = $props();
</script>

{#snippet list(
  heading: string,
  entries: HomeRestoreItem[],
  Icon: typeof Check,
  tone: string,
)}
  {#if entries.length > 0}
    <div>
      <h3 class="text-sm font-semibold text-foreground">{heading}</h3>
      <ul class="mt-2 space-y-1.5">
        {#each entries as entry (entry.id)}
          <li class="flex items-start gap-2 text-sm text-foreground/90">
            <Icon class="mt-0.5 size-4 shrink-0 {tone}" aria-hidden="true" />
            <span class="min-w-0">{entry.text}</span>
          </li>
        {/each}
      </ul>
    </div>
  {/if}
{/snippet}

<Modal
  title={tr("homeRestore.preview.title")}
  description={tr("homeRestore.asOf", { when: formatRestoreMoment(copyAt) })}
  maxWidth="xl"
  testId="home-restore-preview"
  {onClose}
>
  <div class="space-y-5">
    {#if notice}
      <div
        {@attach (box) => box.scrollIntoView({ block: "nearest" })}
        class="rounded-md border border-warning/40 bg-warning/10 p-3 text-sm text-foreground"
        role="alert"
        data-testid="home-restore-notice"
      >
        <p>{notice.text}</p>
        {#if notice.ownTab}
          <a
            class="mt-2 inline-block text-sm font-medium text-primary underline-offset-4 hover:underline"
            href={ownTabHref(stackId)}
            target="_blank"
            rel="noopener">{tr("homeRestore.ownTab")}</a
          >
        {/if}
        {#if PLAN_REASONS.includes(notice.details ?? "")}
          <a
            class="mt-2 inline-block text-sm font-medium text-primary underline-offset-4 hover:underline"
            href={planHref()}
            target="_blank"
            rel="noopener">{tr("maintenance.choosePlan")}</a
          >
        {/if}
      </div>
    {/if}
    <div class="grid gap-5 sm:grid-cols-2">
      {@render list(
        tr("homeRestore.preview.back"),
        comesBack,
        Check,
        "text-success",
      )}
      {@render list(
        tr("homeRestore.preview.lost"),
        lost,
        Minus,
        "text-muted-foreground",
      )}
    </div>
    {@render list(
      tr("homeRestore.preview.after"),
      afterwards,
      ArrowRight,
      "text-primary rtl:rotate-180",
    )}
    <div
      class="space-y-2.5 border-t border-border pt-4 text-sm text-foreground"
    >
      <p class="flex items-start gap-2">
        <KeyRound
          class="mt-0.5 size-4 shrink-0 text-primary"
          aria-hidden="true"
        />
        <span class="min-w-0">{tr("homeRestore.preview.kombifyOpens")}</span>
      </p>
      <p class="flex items-start gap-2">
        <ServerOff
          class="mt-0.5 size-4 shrink-0 text-warning"
          aria-hidden="true"
        />
        <span class="min-w-0">{tr("homeRestore.preview.oldServer")}</span>
      </p>
    </div>
  </div>
  {#snippet footer()}
    <Button variant="secondary" disabled={starting} onclick={onClose}>
      {tr("common.cancel")}
    </Button>
    <Button
      variant="primary"
      testId="home-restore-start"
      disabled={starting}
      onclick={onConfirm}
    >
      {starting
        ? tr("homeRestore.starting")
        : tr("homeRestore.preview.confirm")}
    </Button>
  {/snippet}
</Modal>
