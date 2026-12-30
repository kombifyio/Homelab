<script lang="ts">
  import type { Snippet } from "svelte";
  import { Info } from "@lucide/svelte";
  import { positionWizardInfo } from "../info-panel.js";
  import type { UseCaseCatalogComponent } from "#lib/api/useCaseCatalog.js";
  import { tr } from "#lib/i18n.svelte.js";
  import ServiceComparison from "./ServiceComparison.svelte";

  let {
    service,
    useCase,
    status,
    collapsed = false,
    children,
    oninfo,
  }: {
    service: UseCaseCatalogComponent;
    useCase: string;
    status: string;
    collapsed?: boolean;
    /** A package summary opens the same information from the entire app. */
    children?: Snippet;
    oninfo: (app: UseCaseCatalogComponent, trigger: HTMLButtonElement) => void;
  } = $props();

  const id = $props.id();
  let trigger: HTMLButtonElement;
  let visible = $state(false);
  let returning = false;
  let timer: ReturnType<typeof setTimeout> | undefined;

  function cancelTimer() {
    clearTimeout(timer);
    timer = undefined;
  }

  function close() {
    cancelTimer();
    visible = false;
  }

  // Closing a dialog can fire pointerenter under a stationary mouse.
  // Wait for real movement before opening another comparison.
  function hover(event: PointerEvent) {
    if (event.pointerType !== "mouse" || visible || timer !== undefined) return;
    timer = setTimeout(() => {
      timer = undefined;
      visible = true;
    }, 160);
  }

  function leave(event: PointerEvent) {
    if (event.pointerType !== "mouse") return;
    cancelTimer();
    // Bridge the gap between the icon and the preview. Keyboard focus keeps
    // its description until the person tabs away or presses Escape.
    if (!trigger.matches(":focus-visible")) timer = setTimeout(close, 200);
  }

  function focus(event: FocusEvent) {
    // A genuine tab from a neighbour still opens a peek if the dialog was
    // dismissed while its trigger was hidden by a change in card width.
    const from = event.relatedTarget;
    const restored =
      returning && (!(from instanceof Element) || from.closest("dialog"));
    if (!restored && trigger.matches(":focus-visible")) {
      cancelTimer();
      visible = true;
    }
    returning = false;
  }

  function inspect() {
    close();
    // The full sheet restores focus to this very button on dismissal.
    returning = true;
    oninfo(service, trigger);
  }

  function place(panel: HTMLElement) {
    return positionWizardInfo(panel, trigger, close);
  }
  $effect(() => cancelTimer);
</script>

<button
  type="button"
  class="service-info"
  class:withName={!!children}
  data-testid={`service-info-${collapsed ? "summary-" : ""}${service.id}`}
  bind:this={trigger}
  aria-label={tr("wizard.tip.moreAbout", { topic: service.name })}
  aria-describedby={visible ? id : undefined}
  aria-haspopup="dialog"
  onpointerenter={cancelTimer}
  onpointermove={hover}
  onpointerleave={leave}
  onfocus={focus}
  onblur={close}
  onclick={inspect}
>
  {@render children?.()}
  <Info size={15} strokeWidth={1.9} aria-hidden="true" />
</button>
{#if visible}
  <div
    {id}
    class="service-peek"
    popover="hint"
    role="tooltip"
    use:place
    onpointerdown={(event) => {
      if (event.pointerType === "mouse") event.preventDefault();
    }}
    onpointerenter={cancelTimer}
    onpointerleave={leave}
  >
    <div class="heading">
      <strong>{service.name}</strong>
      <span>{status}</span>
    </div>
    <ServiceComparison {service} {useCase} brief />
  </div>
{/if}

<style>
  .service-info {
    display: grid;
    place-items: center;
    align-self: stretch;
    width: 30px;
    min-height: 32px;
    flex: none;
    color: var(--muted-foreground);
    border-radius: var(--radius-control, 10px);
    cursor: pointer;
  }
  .service-info.withName {
    display: flex;
    align-items: center;
    gap: 7px;
    width: auto;
    min-width: 0;
    min-height: 36px;
    padding: 3px 10px;
    text-align: start;
    border: 1px solid var(--border);
  }
  .withName :global(svg) {
    flex-shrink: 0;
  }
  @container goal-card (max-width: 22rem) {
    .service-info.withName {
      padding-inline: 6px;
      gap: 4px;
    }
  }
  .service-info:is(:hover, :focus-visible, [aria-describedby]) {
    background: color-mix(in oklch, var(--primary) 10%, transparent);
    color: var(--primary);
  }
  .service-info:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 1px;
  }
  .service-peek {
    position: fixed;
    inset: auto;
    margin: 0;
    z-index: 50;
    width: min(440px, calc(100vw - 16px));
    max-height: calc(100dvh - 16px);
    overflow: auto;
    overscroll-behavior: contain;
    padding: 14px;
    border-radius: var(--radius-card, 14px);
    border: 1px solid var(--border);
    color: var(--foreground);
    background: var(--popover, var(--card));
    box-shadow: 0 12px 40px -10px rgb(0 0 0 / 0.26);
    text-align: start;
    overflow-wrap: anywhere;
  }
  .heading {
    display: flex;
    flex-wrap: wrap;
    justify-content: space-between;
    align-items: baseline;
    gap: 4px 12px;
    margin-block-end: 10px;
    line-height: 1.35;
  }
  .heading strong {
    font-size: 16px;
    font-weight: 650;
  }
  .heading span {
    font-size: 12px;
    color: var(--muted-foreground);
  }
  @media (pointer: coarse) {
    .service-info.withName {
      min-height: 44px;
    }
    .service-info {
      width: 40px;
      min-height: 40px;
    }
  }
</style>
