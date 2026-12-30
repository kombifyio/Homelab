<!--
  HomeRestore - the server of a homelab that kombify operates is gone. The
  homelab's own page says so. While the provider may still have the server, the
  first offer starts it again; the other one brings the homelab back from its
  backup onto a new server. The same place then shows how far it is and, once
  the homelab answers again, what is left to do. It is hidden while the server
  answers. A link from elsewhere (`/dashboard?restore=<deployment>`) opens the
  preview, or says why nothing can be brought back.

  Homelab decides everything (GET/POST home-restore); this component words its
  codes and sends the one request the answer names. An unknown code falls back
  to a general sentence with the code under the technical details.
-->
<script lang="ts">
  import type { Snippet } from "svelte";
  import { Check, RotateCcw, ServerOff, TriangleAlert } from "@lucide/svelte";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatRelative } from "#lib/dashboard/time.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { planHref } from "#lib/support/plan.js";
  import { createHomeRestoreController } from "./home-restore-controller.svelte.js";
  import {
    PLAN_REASONS,
    type HomeRestoreState,
  } from "./home-restore-helpers.js";
  import HomeRestorePreviewModal from "./HomeRestorePreviewModal.svelte";
  import HomeRestoreStatusDetails from "./HomeRestoreStatusDetails.svelte";

  interface Props {
    stackId: string;
    /** Shown above the title when the person has several homelabs. */
    name?: string;
    /** The server is no longer in the inventory, not merely silent. */
    serverGone?: boolean;
    /** Opened through a link: refusals show, and the preview opens. */
    asked?: boolean;
    /** The way on from a failed set-up where the restore names none itself. */
    failureHelp?: Snippet;
    /** What this place shows now, so the page can step back. */
    onState?: (state: HomeRestoreState) => void;
    onChanged?: () => void | Promise<void>;
  }

  let {
    stackId,
    name = "",
    serverGone = false,
    asked = false,
    failureHelp,
    onState,
    onChanged,
  }: Props = $props();

  const ctrl = createHomeRestoreController({
    getStackId: () => stackId,
    getServerGone: () => serverGone,
    getAsked: () => asked,
    getOnState: () => onState,
    getOnChanged: () => onChanged,
  });

  const ICONS = {
    offer: { icon: ServerOff, tone: "bg-warning/15 text-warning" },
    refused: { icon: ServerOff, tone: "bg-warning/15 text-warning" },
    stopped: {
      icon: TriangleAlert,
      tone: "bg-destructive/10 text-destructive",
    },
    running: { icon: RotateCcw, tone: "bg-primary/10 text-primary" },
    done: { icon: Check, tone: "bg-success/15 text-success" },
  };
  const look = $derived(
    ICONS[
      ctrl.stopped ? "stopped" : ctrl.mode === "hidden" ? "offer" : ctrl.mode
    ],
  );
</script>

{#if ctrl.mode !== "hidden"}
  {@const Icon = look.icon}
  <section
    data-kx="plate"
    class="p-4 sm:p-5"
    aria-labelledby="home-restore-title-{stackId}"
    data-testid="home-restore"
    data-state={ctrl.stopped ? "stopped" : ctrl.mode}
    data-phase={ctrl.view?.phase}
    data-reason={ctrl.reason}
  >
    <!-- Done is a small way out beside the title, not an action of its own. -->
    <div
      class="flex gap-4 sm:flex-row sm:items-center {ctrl.mode === 'done'
        ? 'items-start'
        : 'flex-col'}"
    >
      <div class="flex min-w-0 flex-1 items-start gap-3">
        <span
          class="grid size-10 shrink-0 place-items-center rounded-full {look.tone}"
        >
          <Icon class="size-5" aria-hidden="true" />
        </span>
        <div class="min-w-0" role="status">
          {#if name}
            <p class="truncate text-xs text-muted-foreground">{name}</p>
          {/if}
          <h2
            id="home-restore-title-{stackId}"
            class="text-lg leading-tight font-semibold text-foreground"
          >
            {ctrl.title}
          </h2>
          <p class="mt-1 text-sm text-muted-foreground">
            {ctrl.line}
            {#if (ctrl.mode === "offer" || ctrl.mode === "refused") && !ctrl.answers && ctrl.view?.server?.last_seen_at}
              <span class="whitespace-nowrap">
                {tr("homeRestore.lastSeen", {
                  when: formatRelative(ctrl.view.server.last_seen_at),
                })}
              </span>
            {/if}
          </p>
        </div>
      </div>

      {#if (ctrl.mode === "offer" || ctrl.mode === "refused") && ctrl.view?.restart}
        <Button
          variant="primary"
          class="w-full sm:w-auto"
          testId="home-restore-start-server"
          disabled={ctrl.continuing}
          onclick={() =>
            ctrl.view?.restart && void ctrl.startServer(ctrl.view.restart)}
        >
          {ctrl.continuing
            ? tr("homeRestore.starting")
            : tr("homeRestore.startServer")}
        </Button>
      {/if}
      {#if ctrl.mode === "offer"}
        <Button
          variant={ctrl.view?.restart ? "secondary" : "primary"}
          class="w-full sm:w-auto"
          testId="home-restore-open"
          onclick={ctrl.openPreview}
        >
          {tr("homeRestore.action")}
        </Button>
      {:else if PLAN_REASONS.includes(ctrl.reason) && (ctrl.mode === "refused" || ctrl.paused)}
        <LinkButton
          variant={ctrl.view?.restart ? "secondary" : "primary"}
          href={planHref()}
          target="_blank"
          rel="noopener"
          >{tr(
            ctrl.reason === "subscription_paused"
              ? "homeRestore.subscription"
              : "maintenance.choosePlan",
          )}</LinkButton
        >
        {#if ctrl.paused && !ctrl.notice?.ownTab && ctrl.view?.next?.action === "continue"}
          {@render goOn("secondary")}
        {/if}
      {:else if ctrl.mode === "refused" && ctrl.reason === "restore_state_unavailable"}
        <Button variant="secondary" size="sm" onclick={() => void ctrl.read()}>
          {tr("common.retry")}
        </Button>
      {:else if ctrl.stopped && !ctrl.needsHelp && !ctrl.notice?.ownTab && (ctrl.view?.next || ctrl.notice)}
        {@render goOn("primary")}
      {:else if ctrl.mode === "done"}
        <Button
          variant="secondary"
          size="sm"
          testId="home-restore-done"
          onclick={ctrl.markSeen}
        >
          {tr("homeRestore.done.close")}
        </Button>
      {/if}
    </div>

    <HomeRestoreStatusDetails
      {stackId}
      mode={ctrl.mode}
      view={ctrl.view}
      reason={ctrl.reason}
      step={ctrl.step}
      stopped={ctrl.stopped}
      needsHelp={ctrl.needsHelp}
      notice={ctrl.notice}
      missing={ctrl.missing}
      technical={ctrl.technical}
      {failureHelp}
    />
  </section>
{/if}

{#snippet goOn(variant: "primary" | "secondary")}
  <Button
    {variant}
    class="w-full sm:w-auto"
    testId="home-restore-continue"
    disabled={ctrl.starting}
    onclick={() => void ctrl.proceed()}
  >
    {ctrl.starting
      ? tr("homeRestore.starting")
      : tr(
          ctrl.view?.next?.action === "start_server"
            ? "homeRestore.startServer"
            : "homeRestore.continue",
        )}
  </Button>
{/snippet}

{#if ctrl.previewOpen && ctrl.view?.copy && ctrl.mode === "offer"}
  <HomeRestorePreviewModal
    {stackId}
    copyAt={ctrl.view.copy.at}
    starting={ctrl.starting}
    notice={ctrl.notice}
    comesBack={ctrl.comesBack}
    lost={ctrl.lost}
    afterwards={ctrl.afterwards}
    onClose={ctrl.closePreview}
    onConfirm={() => void ctrl.start()}
  />
{/if}
