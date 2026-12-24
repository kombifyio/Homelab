<script lang="ts">
  /**
   * The Companion in the rail head (and the phone top bar): one Kubi icon with
   * two lights, left the Companion panel inside Homelab, right the PC
   * Companion (Kubi on the desktop).
   *
   * Hovering or focusing it names both states and changes nothing; a click
   * pins a small dialog with one switch for each. The panel switch is the
   * person's own choice for this app (`companionPanel.svelte.ts`); expanding
   * or minimising the panel is a separate action. The PC switch is the
   * desktop Companion's own `enabled` over the Windows client's bridge, the
   * same controller as the Companion settings tab (`shared.svelte.ts`), held
   * by the Companion for every kombify app on this PC; Homelab keeps no copy.
   * Without the bridge (a browser, the hosted web app) the PC side says so and
   * offers no write, while the panel stays usable on its own.
   */
  import { onMount, untrack } from "svelte";
  import { Settings as SettingsIcon, X } from "@lucide/svelte";
  import { TRANSIENT_PANEL_DISMISS_EVENT } from "@kombiverselabs/ui/shell";
  import { tr } from "#lib/i18n.svelte.js";
  import { companion } from "#lib/companion/ask.svelte.js";
  import { hasCompanionBridge } from "#lib/client/companion-bridge.js";
  import { hasLocalAiBridge } from "#lib/client/local-ai-bridge.js";
  import { deploymentMode } from "#lib/stores/deploymentMode.js";
  import { features } from "#lib/stores/features.js";
  import {
    companionPanel,
    companionPanelPlace,
  } from "#lib/stores/companionPanel.svelte.js";
  import type { CompanionSettingsState } from "#lib/settings/companion/controller.js";
  import { companionSettingsLabels } from "#lib/settings/companion/labels.js";
  import { companionSettingsView } from "#lib/settings/companion/model.js";
  import {
    companionSettingsController,
    companionSettingsReadFailure,
  } from "#lib/settings/companion/shared.svelte.js";
  import KubiMark from "./KubiMark.svelte";
  import {
    panelStatus,
    pcStatus,
    type CompanionStatus,
    type CompanionTone,
  } from "./companion-header-status.js";

  type Slot = "panel" | "pc";
  const SLOTS: readonly Slot[] = ["panel", "pc"];

  /** "off" is hollow, so a light is not told by colour alone. */
  const LIGHT: Record<CompanionTone, string> = {
    ready: "bg-success",
    off: "ring-1 ring-inset ring-muted-foreground",
    busy: "bg-muted-foreground motion-safe:animate-pulse",
    error: "bg-destructive",
  };

  interface Props {
    /** The side the hint and the dialog line up with. */
    align?: "start" | "end";
    class?: string;
  }

  let { align = "end", class: className = "" }: Props = $props();

  const uid = $props.id();
  const popoverId = `${uid}-dialog`;
  const titleId = `${uid}-title`;

  // Fixed for this window's lifetime (the app renders client-side only).
  const bridge = hasCompanionBridge();
  const framed = typeof window !== "undefined" && window.parent !== window;
  let pcState = $state<CompanionSettingsState | null>(null);

  let open = $state(false);
  let hint = $state(false);
  let root = $state<HTMLDivElement | null>(null);
  let button = $state<HTMLButtonElement | null>(null);
  let popover = $state<HTMLDivElement | null>(null);
  let hintTimer: ReturnType<typeof setTimeout> | undefined;

  const place = $derived(
    companionPanelPlace({ framed, mode: $deploymentMode.mode }),
  );
  // Settings › AI providers, where the person picks an AI of their own.
  const allFeatures = features.allFeatures;
  const ownAi = $derived(
    hasLocalAiBridge() &&
      ($allFeatures.get("local_ai_providers")?.enabled ?? false),
  );
  const panel = $derived(
    panelStatus({
      enabled: companionPanel.enabled,
      place,
      mounted: companion.available,
      open: companion.isOpen,
      ownAi,
    }),
  );
  const pcBusy = $derived(pcState?.pending.has("enabled") ?? false);
  // The refusal of the last `enabled` write, in the settings tab's words. The
  // controller keeps it until the next write or a snapshot with another value.
  const pcRefusal = $derived(
    pcState?.refusals.enabled
      ? companionSettingsView(pcState, companionSettingsLabels())
          .groups.find((group) => group.id === "companion")
          ?.rows.find((row) => row.key === "enabled")?.refusal
      : undefined,
  );
  const pc = $derived(
    pcStatus({
      bridge,
      state: pcState,
      readFailure: companionSettingsReadFailure.current,
      busy: pcBusy,
      refusal: pcRefusal,
    }),
  );
  const pcEnabled = $derived(pcState?.snapshot?.enabled ?? false);
  // No write without the bridge, before the first snapshot or while one runs:
  // the `enabled` write is the only install the bridge offers, and the shell
  // runs one install at a time (`CompanionInstaller.InstallAsync`). The
  // one-time upgrade inside a read exposes no state to lock on.
  const pcLocked = $derived(!bridge || !pcState?.snapshot || pcBusy);
  // A state with a failure carries its reason into the closed control too.
  const spoken = (status: CompanionStatus) =>
    status.tone === "error" && status.reason
      ? `${status.label}, ${status.reason}`
      : status.label;
  const tones = $derived<Record<Slot, CompanionTone>>({
    panel: panel.tone,
    pc: pc.tone,
  });
  const hintLines = $derived<
    { slot: Slot; name: string; status: CompanionStatus }[]
  >([
    { slot: "panel", name: tr("companion.header.panel.name"), status: panel },
    { slot: "pc", name: tr("companion.header.pc.name"), status: pc },
  ]);
  const side = $derived(align === "end" ? "end-0" : "start-0");

  onMount(() => {
    const closeOnDismiss = () => (open = false);
    window.addEventListener(TRANSIENT_PANEL_DISMISS_EVENT, closeOnDismiss);
    let stop = () => {};
    if (bridge) {
      const controller = companionSettingsController();
      const unsubscribe = controller.subscribe((next) => (pcState = next));
      pcState = controller.getState();
      // Reading installs nothing new; only switching on installs (README
      // "Carried installer" for the one-time upgrade of an AppLink v1 Companion).
      const release = controller.retain();
      stop = () => {
        unsubscribe();
        release();
      };
    }
    return () => {
      clearTimeout(hintTimer);
      window.removeEventListener(TRANSIENT_PANEL_DISMISS_EVENT, closeOnDismiss);
      stop();
    };
  });

  function hintAfter(show: boolean, ms: number) {
    clearTimeout(hintTimer);
    hintTimer = setTimeout(() => (hint = show), ms);
  }
  function hintNow(show: boolean) {
    clearTimeout(hintTimer);
    hint = show;
  }

  function close(returnFocus: boolean) {
    open = false;
    if (returnFocus) button?.focus();
  }

  // Pinned until Escape, the close button, a press outside or focus leaving.
  $effect(() => {
    if (!open) return;
    untrack(() =>
      popover?.querySelector<HTMLElement>('[role="switch"]')?.focus(),
    );
    const onPointerDown = (event: PointerEvent) => {
      if (!root?.contains(event.target as Node)) open = false;
    };
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      // Consumed here: the drawer or a panel below must not close on the same key.
      event.preventDefault();
      close(true);
    };
    document.addEventListener("pointerdown", onPointerDown);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown);
      document.removeEventListener("keydown", onKey);
    };
  });

  // The hover hint is dismissible without moving the pointer (WCAG 1.4.13).
  $effect(() => {
    if (!hint || open) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") hintNow(false);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  });

  function togglePanel() {
    companionPanel.set(!companionPanel.enabled);
  }

  function togglePc() {
    if (pcLocked || !bridge) return;
    // Switching on while no Companion is installed installs the one the client
    // carries: the person's own action, as on the settings tab.
    void companionSettingsController().write("enabled", !pcEnabled);
  }
</script>

{#snippet lights(only: Slot | undefined, extra: string)}
  <span
    aria-hidden="true"
    dir="ltr"
    class="flex shrink-0 gap-[2px] rounded-full bg-card p-[2px] ring-1 ring-border {extra}"
  >
    {#each SLOTS as slot (slot)}
      {@const lit = only === undefined || only === slot}
      <span
        data-slot={slot}
        data-tone={lit ? tones[slot] : "slot"}
        class="size-[7px] rounded-full {lit
          ? LIGHT[tones[slot]]
          : 'ring-1 ring-inset ring-border'}"
      ></span>
    {/each}
  </span>
{/snippet}

{#snippet row(
  slot: Slot,
  name: string,
  scope: string,
  status: CompanionStatus,
  checked: boolean,
  locked: boolean,
  onToggle: () => void,
)}
  <div
    data-testid={`companion-header-${slot}`}
    class="grid grid-cols-[auto_1fr] gap-2.5 border-t border-border px-3 py-2.5"
  >
    {@render lights(slot, "mt-1 h-fit")}
    <div class="min-w-0">
      <div class="flex items-center justify-between gap-2">
        <span id={`${uid}-${slot}-name`} class="min-w-0 text-sm font-semibold">
          {name}
        </span>
        <button
          type="button"
          role="switch"
          data-testid={`companion-header-${slot}-switch`}
          aria-checked={checked}
          aria-labelledby={`${uid}-${slot}-name`}
          aria-describedby={`${uid}-${slot}-status`}
          aria-disabled={locked || undefined}
          class="inline-flex min-h-9 shrink-0 items-center gap-2 rounded-full px-2 text-xs font-medium text-foreground hover:bg-accent aria-disabled:cursor-not-allowed aria-disabled:opacity-60 aria-disabled:hover:bg-transparent"
          onclick={() => {
            if (!locked) onToggle();
          }}
        >
          <span aria-hidden="true">
            {checked
              ? tr("companion.settings.values.on")
              : tr("companion.settings.values.off")}
          </span>
          <span
            aria-hidden="true"
            class="relative inline-block h-5 w-9 shrink-0 rounded-full transition-colors motion-reduce:transition-none {checked
              ? 'bg-primary'
              : 'bg-muted-foreground/40'}"
          >
            <span
              class="absolute top-0.5 h-4 w-4 rounded-full bg-background shadow transition-[inset-inline-start] motion-reduce:transition-none {checked
                ? 'start-[1.125rem]'
                : 'start-0.5'}"
            ></span>
          </span>
        </button>
      </div>
      <p class="text-xs text-muted-foreground">{scope}</p>
      <p
        id={`${uid}-${slot}-status`}
        aria-live="polite"
        data-testid={`companion-header-${slot}-status`}
        data-tone={status.tone}
        class="mt-1.5 flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-xs"
      >
        <span
          aria-hidden="true"
          class="size-2 shrink-0 rounded-full {LIGHT[status.tone]}"
        ></span>
        <span class="font-semibold text-foreground">{status.label}</span>
        {#if status.reason}
          <span
            class={status.tone === "error"
              ? "text-destructive"
              : "text-muted-foreground"}>· {status.reason}</span
          >
        {/if}
      </p>
      {#if slot === "panel" && status.tone === "ready"}
        <button
          type="button"
          data-testid="companion-header-panel-open"
          class="mt-1.5 min-h-7 rounded-lg border border-border bg-card px-2.5 text-xs font-medium text-foreground hover:bg-accent"
          onclick={() => companion.setOpen(!companion.isOpen)}
        >
          {companion.isOpen
            ? tr("companion.header.panel.minimize")
            : tr("companion.header.panel.open")}
        </button>
      {:else if slot === "panel" && place === "no-account" && ownAi}
        <a
          href="/settings?tab=ai-providers"
          data-testid="companion-header-own-ai"
          class="mt-1.5 inline-flex min-h-7 items-center rounded-lg border border-border bg-card px-2.5 text-xs font-medium text-foreground hover:bg-accent"
          onclick={() => close(false)}
        >
          {tr("companion.header.panel.ownAi")}
        </a>
      {/if}
    </div>
  </div>
{/snippet}

<div
  bind:this={root}
  data-testid="companion-header"
  role="group"
  aria-label={tr("companion.header.title")}
  class="relative shrink-0 {className}"
  onpointerenter={(event) => {
    if (event.pointerType !== "touch") hintAfter(true, 200);
  }}
  onpointerleave={() => hintAfter(false, 120)}
  onfocusout={(event) => {
    const next = event.relatedTarget;
    if (open && next instanceof Node && !root?.contains(next)) open = false;
  }}
>
  <button
    bind:this={button}
    type="button"
    data-testid="companion-header-button"
    aria-label={tr("companion.header.summary", {
      panel: spoken(panel),
      pc: spoken(pc),
    })}
    aria-haspopup="dialog"
    aria-expanded={open}
    aria-controls={open ? popoverId : undefined}
    class="relative flex size-9 shrink-0 items-center justify-center rounded-lg transition-colors motion-reduce:transition-none {open
      ? 'bg-accent text-foreground'
      : 'text-muted-foreground hover:bg-accent hover:text-foreground'}"
    onclick={() => {
      hintNow(false);
      open = !open;
    }}
    onfocus={(event) => {
      if (!open && event.currentTarget.matches(":focus-visible")) hintNow(true);
    }}
    onblur={() => hintNow(false)}
  >
    <KubiMark size={20} class="size-5" />
    {@render lights(undefined, "absolute right-0 bottom-0.5")}
  </button>

  {#if hint && !open}
    <!-- Visual only: the button's name already carries both states. The top
         padding bridges the gap, so the pointer can rest on the hint. -->
    <div
      aria-hidden="true"
      data-testid="companion-header-hint"
      class="absolute {side} top-full z-50 w-max max-w-[18rem] pt-1.5"
    >
      <div
        class="rounded-lg border border-border bg-card p-2.5 text-xs text-foreground shadow-lg"
      >
        <div class="text-sm font-semibold">{tr("companion.header.title")}</div>
        {#each hintLines as line (line.slot)}
          <div class="mt-1.5 flex items-center gap-2">
            {@render lights(line.slot, "")}
            <span class="text-muted-foreground">
              {line.name}:
              <span class="font-semibold text-foreground"
                >{line.status.label}</span
              >{#if line.status.tone === "error" && line.status.reason}
                · {line.status.reason}{/if}
            </span>
          </div>
        {/each}
        <div class="mt-1.5 text-muted-foreground">
          {tr("companion.header.clickHint")}
        </div>
      </div>
    </div>
  {/if}

  {#if open}
    <div
      bind:this={popover}
      id={popoverId}
      role="dialog"
      aria-labelledby={titleId}
      data-testid="companion-header-popover"
      class="absolute {side} top-full z-50 mt-1.5 w-[19rem] max-w-[calc(100vw-1rem)] overflow-hidden rounded-xl border border-border bg-card text-foreground shadow-xl"
    >
      <div class="flex items-center justify-between py-1.5 ps-3 pe-1.5">
        <h2 id={titleId} class="text-sm font-semibold">
          {tr("companion.header.title")}
        </h2>
        <button
          type="button"
          data-testid="companion-header-close"
          aria-label={tr("companion.header.close")}
          class="flex size-8 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground"
          onclick={() => close(true)}
        >
          <X class="size-4" aria-hidden="true" />
        </button>
      </div>
      {@render row(
        "panel",
        tr("companion.header.panel.name"),
        tr("companion.header.panel.scope"),
        panel,
        companionPanel.enabled && place !== "no-account",
        place === "no-account",
        togglePanel,
      )}
      {@render row(
        "pc",
        tr("companion.header.pc.name"),
        tr("companion.header.pc.scope"),
        pc,
        pcEnabled,
        pcLocked,
        togglePc,
      )}
      {#if bridge}
        <div class="border-t border-border p-1">
          <a
            href="/settings?tab=companion"
            data-testid="companion-header-settings"
            onclick={() => close(false)}
            class="flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
          >
            <SettingsIcon class="size-4" aria-hidden="true" />
            {tr("companion.header.settings")}
          </a>
        </div>
      {/if}
    </div>
  {/if}
</div>
