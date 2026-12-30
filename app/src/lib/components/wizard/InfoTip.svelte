<!--
  Small info icon that explains one wizard option and links its guide.

  It opens on hover (pointer devices), on keyboard focus and on click (touch),
  and stays open while the pointer is over the icon or the plate so the guide
  link can be reached. Unlike CardHelpHint the plate takes pointer events, so
  the tip is always a sibling of the option it explains, never inside its
  <button> or <label>: nested, it would join the option's accessible name and
  a click on the plate would select the option.

  placement="corner" pins the tip to the top-end corner of the nearest
  positioned ancestor; the host sets --info-tip-top / --info-tip-end.
-->
<script lang="ts">
  import { positionWizardInfo } from "./info-panel.js";
  import { Info, ArrowUpRight } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { docsUrl } from "#lib/docs-links.js";

  interface Props {
    /** Name of the explained option, for the button's accessible label. */
    topic: string;
    text: string;
    /** docs.kombify.io path, optionally with `#anchor`. */
    docs?: string;
    placement?: "inline" | "corner";
  }

  let { topic, text, docs, placement = "inline" }: Props = $props();

  const plateId = $props.id();
  let open = $state(false);
  let pinned = $state(false);
  let root = $state<HTMLSpanElement | null>(null);
  let trigger: HTMLButtonElement;
  let closeTimer: ReturnType<typeof setTimeout> | undefined;

  function show() {
    clearTimeout(closeTimer);
    open = true;
  }

  function place(panel: HTMLElement) {
    return positionWizardInfo(panel, trigger, close);
  }

  function scheduleClose() {
    if (pinned) return;
    clearTimeout(closeTimer);
    // Grace period so the pointer can travel from the icon to the plate.
    closeTimer = setTimeout(() => (open = false), 160);
  }

  function close() {
    clearTimeout(closeTimer);
    open = false;
    pinned = false;
  }

  function toggle() {
    if (pinned) close();
    else {
      pinned = true;
      show();
    }
  }

  function onPointerEnter(event: PointerEvent) {
    if (event.pointerType === "mouse") show();
  }

  function onPointerLeave(event: PointerEvent) {
    if (event.pointerType === "mouse") scheduleClose();
  }

  function onFocusOut(event: FocusEvent) {
    const next = event.relatedTarget;
    if (next instanceof Node && root?.contains(next)) return;
    close();
  }

  $effect(() => {
    if (!open) return;
    const onClick = (event: MouseEvent) => {
      const target = event.target;
      if (target instanceof Node && root?.contains(target)) return;
      close();
    };
    document.addEventListener("click", onClick);
    return () => document.removeEventListener("click", onClick);
  });

  $effect(() => () => clearTimeout(closeTimer));
</script>

<span
  bind:this={root}
  class="info-tip"
  data-placement={placement}
  role="presentation"
  onpointerenter={onPointerEnter}
  onpointerleave={onPointerLeave}
  onfocusout={onFocusOut}
>
  <button
    type="button"
    class="info-trigger"
    bind:this={trigger}
    aria-label={tr("wizard.tip.moreAbout").replace("{topic}", topic)}
    aria-expanded={open}
    aria-controls={open ? plateId : undefined}
    aria-describedby={open ? plateId : undefined}
    data-testid="info-tip"
    onclick={toggle}
    onfocus={() => show()}
  >
    <Info size={14} strokeWidth={1.8} aria-hidden="true" />
  </button>
  {#if open}
    <span
      class="info-plate"
      id={plateId}
      role="note"
      popover="manual"
      use:place
    >
      <span class="info-text">{text}</span>
      {#if docs}
        <a
          href={docsUrl(docs)}
          target="_blank"
          rel="noopener noreferrer"
          data-testid="info-tip-docs"
          >{tr("wizard.tip.readGuide")}<ArrowUpRight
            size={13}
            aria-hidden="true"
          /></a
        >
      {/if}
    </span>
  {/if}
</span>

<style>
  .info-tip {
    position: relative;
    display: inline-flex;
    flex: none;
    vertical-align: middle;
  }
  .info-tip[data-placement="corner"] {
    position: absolute;
    top: var(--info-tip-top, 12px);
    inset-inline-end: var(--info-tip-end, 12px);
    z-index: 2;
  }
  .info-trigger {
    display: grid;
    place-items: center;
    width: 24px;
    height: 24px;
    border-radius: 999px;
    color: var(--muted-foreground);
    cursor: help;
    transition: color 150ms;
  }
  .info-trigger:hover,
  .info-trigger[aria-expanded="true"] {
    color: var(--primary);
  }
  .info-trigger:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 1px;
  }
  .info-plate {
    position: fixed;
    inset: auto;
    margin: 0;
    overflow: auto;
    overflow-wrap: anywhere;
    overscroll-behavior: contain;
    z-index: 40;
    display: grid;
    gap: 10px;
    width: min(18rem, calc(100vw - 2rem));
    padding: 12px 14px;
    border: 1px solid var(--border);
    border-radius: 12px;
    background: var(--popover, var(--card));
    color: var(--popover-foreground, var(--foreground));
    box-shadow: 0 12px 32px -12px rgb(0 0 0 / 0.45);
    font-size: 12.5px;
    font-weight: 400;
    line-height: 1.6;
    text-align: start;
    text-transform: none;
    letter-spacing: normal;
    white-space: normal;
    animation: tip-in 120ms ease-out;
  }
  .info-plate a {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    width: fit-content;
    color: var(--primary);
    font-size: 12px;
    text-underline-offset: 3px;
  }
  .info-plate a:hover {
    text-decoration: underline;
  }
  .info-plate a:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  @keyframes tip-in {
    from {
      opacity: 0;
      transform: translateY(-3px);
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .info-plate {
      animation: none;
    }
  }
</style>
