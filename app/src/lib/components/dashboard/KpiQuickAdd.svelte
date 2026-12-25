<!-- The small "+" at the end of a dashboard figure. One action opens its
     form at once; several open a short menu (on click, and on hover with a
     pointer). An action with a `qr` value shows that QR code in the same
     panel, e.g. the homelab's address to open it on a phone. -->
<script lang="ts" module>
  export interface QuickAction {
    id: string;
    label: string;
    /** Short second line in the menu. */
    hint?: string;
    href?: string;
    onSelect?: () => void;
    /** Shows this text as a QR code instead of navigating. */
    qr?: string;
    testId?: string;
    /** Coach-mark anchor stamped on the "+" when it holds this one action. */
    anchor?: string;
  }
</script>

<script lang="ts">
  import { Plus, QrCode, ChevronLeft } from "@lucide/svelte";
  import { encode } from "uqr";
  import OverlayPanel from "#lib/components/ui/OverlayPanel.svelte";

  interface Props {
    actions: QuickAction[];
    /** Accessible name of the button, e.g. "Add to Servers". */
    label: string;
    testId?: string;
  }

  let { actions, label, testId }: Props = $props();

  let anchor = $state<HTMLElement | null>(null);
  let open = $state(false);
  let qrAction = $state<QuickAction | null>(null);
  let hoverTimer: ReturnType<typeof setTimeout> | undefined;

  const single = $derived(
    actions.length === 1 && !actions[0]?.qr ? actions[0] : null,
  );

  const qrSvg = $derived.by(() => {
    if (!qrAction?.qr) return null;
    const { data, size } = encode(qrAction.qr, { border: 2 });
    let path = "";
    data.forEach((row, y) =>
      row.forEach((on, x) => {
        if (on) path += `M${x} ${y}h1v1h-1z`;
      }),
    );
    return { path, size };
  });

  function close() {
    open = false;
    qrAction = null;
  }
  function choose(action: QuickAction) {
    if (action.qr) {
      qrAction = action;
      return;
    }
    close();
    action.onSelect?.();
  }
  // Hover opens the menu only for a real pointer, after a short pause, so a
  // pointer passing by never pops it up.
  function hoverOpen(event: PointerEvent) {
    if (event.pointerType !== "mouse" || single) return;
    clearTimeout(hoverTimer);
    hoverTimer = setTimeout(() => (open = true), 220);
  }
  function hoverCancel() {
    clearTimeout(hoverTimer);
  }
</script>

{#snippet glyph()}
  <Plus class="h-3.5 w-3.5" aria-hidden="true" />
{/snippet}

{#if single?.href}
  <a
    href={single.href}
    class="kpi-add"
    aria-label={single.label}
    title={single.label}
    data-testid={single.testId ?? testId}
    data-onboarding-anchor={single.anchor}
  >
    {@render glyph()}
  </a>
{:else if single}
  <button
    type="button"
    class="kpi-add"
    aria-label={single.label}
    title={single.label}
    data-testid={single.testId ?? testId}
    data-onboarding-anchor={single.anchor}
    onclick={() => single?.onSelect?.()}
  >
    {@render glyph()}
  </button>
{:else}
  <button
    bind:this={anchor}
    type="button"
    class="kpi-add"
    aria-label={label}
    title={label}
    aria-haspopup="menu"
    aria-expanded={open}
    data-testid={testId}
    onclick={() => (open ? close() : (open = true))}
    onpointerenter={hoverOpen}
    onpointerleave={hoverCancel}
  >
    {@render glyph()}
  </button>
{/if}

{#if open && !single}
  <OverlayPanel
    {anchor}
    {label}
    width={qrAction ? 260 : 280}
    testId={testId ? `${testId}-menu` : undefined}
    onClose={close}
  >
    {#if qrAction && qrSvg}
      <div class="flex flex-col items-center gap-3 p-3">
        <div class="flex w-full items-center gap-1">
          <button
            type="button"
            class="inline-flex h-7 w-7 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
            aria-label={label}
            onclick={() => (qrAction = null)}
          >
            <ChevronLeft class="h-4 w-4 rtl:rotate-180" aria-hidden="true" />
          </button>
          <p class="min-w-0 truncate text-sm font-semibold text-foreground">
            {qrAction.label}
          </p>
        </div>
        <svg
          viewBox="0 0 {qrSvg.size} {qrSvg.size}"
          class="h-48 w-48 rounded-md bg-white"
          shape-rendering="crispEdges"
          role="img"
          aria-label={qrAction.label}
          data-testid="kpi-quick-qr"
        >
          <path d={qrSvg.path} fill="#000" />
        </svg>
        <p class="max-w-full truncate font-mono text-[11px] text-muted-foreground">
          {qrAction.qr}
        </p>
        {#if qrAction.hint}
          <p class="text-center text-xs text-muted-foreground">
            {qrAction.hint}
          </p>
        {/if}
      </div>
    {:else}
      <ul class="flex flex-col p-1.5" role="menu" aria-label={label}>
        {#each actions as action (action.id)}
          <li role="none">
            {#if action.href}
              <a
                role="menuitem"
                href={action.href}
                class="kpi-item"
                data-testid={action.testId}
                onclick={close}
              >
                <span class="kpi-item-label">{action.label}</span>
                {#if action.hint}<span class="kpi-item-hint">{action.hint}</span>{/if}
              </a>
            {:else}
              <button
                role="menuitem"
                type="button"
                class="kpi-item"
                data-testid={action.testId}
                onclick={() => choose(action)}
              >
                <span class="kpi-item-label">
                  {#if action.qr}<QrCode
                      class="h-3.5 w-3.5 text-muted-foreground"
                      aria-hidden="true"
                    />{/if}
                  {action.label}
                </span>
                {#if action.hint}<span class="kpi-item-hint">{action.hint}</span>{/if}
              </button>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </OverlayPanel>
{/if}

<style>
  /* A quiet glyph on the page, no frame: it fills only while it is used. */
  .kpi-add {
    display: inline-flex;
    flex-shrink: 0;
    align-items: center;
    justify-content: center;
    width: 1.5rem;
    height: 1.5rem;
    border: 0;
    border-radius: 999px;
    color: var(--color-muted-foreground);
    background: transparent;
    transition:
      color 120ms ease,
      background-color 120ms ease;
  }
  .kpi-add:hover,
  .kpi-add[aria-expanded="true"] {
    color: var(--color-primary);
    background: color-mix(in oklab, var(--color-primary) 12%, transparent);
  }
  .kpi-add:focus-visible {
    outline: 2px solid var(--color-ring);
    outline-offset: 2px;
  }
  .kpi-item {
    display: flex;
    width: 100%;
    flex-direction: column;
    gap: 0.1rem;
    border-radius: 0.5rem;
    padding: 0.45rem 0.6rem;
    text-align: start;
    text-decoration: none;
    color: var(--color-foreground);
  }
  .kpi-item:hover,
  .kpi-item:focus-visible {
    background: var(--color-muted);
    outline: none;
  }
  .kpi-item-label {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    font-size: 0.8125rem;
    font-weight: 600;
  }
  .kpi-item-hint {
    font-size: 0.7rem;
    color: var(--color-muted-foreground);
  }
  @media (prefers-reduced-motion: reduce) {
    .kpi-add {
      transition: none;
    }
  }
</style>
