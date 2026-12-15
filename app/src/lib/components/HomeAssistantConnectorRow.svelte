<!--
  Home Assistant local connector row.

  Presentation only: one label with an inline (i) disclosure, one status line
  and at most one action. The parent owns reading the state, authorization,
  confirmation and the call itself; this row only reports the click.

  The help expands in flow, never as a floating plate, so nothing clips at
  phone width, inside the card or in RTL.
-->
<script lang="ts">
  import { tick, untrack } from "svelte";
  import { Info, Loader2 } from "@lucide/svelte";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";

  type ConnectorStatus =
    | "loading"
    | "off"
    | "on"
    | "confirmed"
    | "checkSetup"
    | "stale"
    | "replaced"
    | "locked"
    | "unavailable"
    | "working"
    | "uncertain"
    | "unreadable";
  type ConnectorAction = "ensure" | "revoke" | "refresh";
  type Tone = "neutral" | "busy" | "ok" | "attention" | "problem";

  interface Props {
    status: ConnectorStatus;
    confirmedAt?: string;
    previous: "on" | "off" | null;
    refused: boolean;
    action: ConnectorAction | null;
    disabled: boolean;
    onaction: () => void;
  }

  let {
    status,
    confirmedAt,
    action,
    disabled,
    onaction,
    previous,
    refused,
  }: Props = $props();

  const statusKeys = {
    loading: "ui.serviceDetail.connector.loading",
    off: "ui.serviceDetail.connector.off",
    on: "ui.serviceDetail.connector.on",
    confirmed: "ui.serviceDetail.connector.confirmed",
    checkSetup: "ui.serviceDetail.connector.checkSetup",
    stale: "ui.serviceDetail.connector.stale",
    replaced: "ui.serviceDetail.connector.replaced",
    locked: "ui.serviceDetail.connector.locked",
    unavailable: "ui.serviceDetail.connector.unavailable",
    working: "ui.serviceDetail.connector.working",
    uncertain: "ui.serviceDetail.connector.uncertain",
    unreadable: "ui.serviceDetail.connector.unreadable",
  } as const satisfies Record<ConnectorStatus, MessageKey>;

  const actionKeys = {
    ensure: "ui.serviceDetail.connector.ensure",
    revoke: "ui.serviceDetail.connector.revoke",
    refresh: "ui.serviceDetail.connector.refresh",
  } as const satisfies Record<ConnectorAction, MessageKey>;

  const tones = {
    loading: "busy",
    working: "busy",
    off: "neutral",
    on: "ok",
    confirmed: "neutral",
    checkSetup: "attention",
    stale: "attention",
    replaced: "attention",
    locked: "attention",
    unavailable: "attention",
    uncertain: "attention",
    unreadable: "problem",
  } as const satisfies Record<ConnectorStatus, Tone>;

  const uid = $props.id();
  const helpId = `${uid}-help`;
  const statusId = `${uid}-status`;

  let open = $state(false);
  let disclosureEl = $state<HTMLButtonElement>();
  let actionEl = $state<HTMLButtonElement>();

  const busy = $derived(tones[status] === "busy");
  const tone = $derived(refused && !busy ? "problem" : tones[status]);
  // Stays focusable while blocked (aria-disabled, not disabled), so keyboard
  // and screen-reader users keep their place when the parent locks the row.
  const blocked = $derived(disabled || busy);

  function run() {
    if (blocked) return;
    onaction();
  }

  function onActionClick(event: MouseEvent) {
    // A double click reports detail 2 on its second click: one call only.
    if (event.detail > 1) return;
    run();
  }

  function onActionKeydown(event: KeyboardEvent) {
    // A held Enter or Space repeats; the browser turns each repeat into a
    // click, so swallow repeats before they become calls.
    if (event.repeat && (event.key === "Enter" || event.key === " ")) {
      event.preventDefault();
    }
  }

  // When the action leaves the row while it has focus, hand focus to the
  // disclosure instead of letting it fall to the page body. Runs before the
  // DOM update, while the old button is still the active element.
  $effect.pre(() => {
    if (action !== null) return;
    untrack(() => {
      if (actionEl && actionEl === document.activeElement) {
        void tick().then(() => disclosureEl?.focus());
      }
    });
  });
</script>

<div
  class="ha-connector"
  data-testid="home-assistant-local"
  data-status={status}
  data-tone={tone}
>
  <div class="ha-connector__line">
    <button
      bind:this={disclosureEl}
      type="button"
      class="ha-connector__disclosure"
      aria-expanded={open}
      aria-controls={helpId}
      onclick={() => (open = !open)}
    >
      <Info class="ha-connector__info" size={16} aria-hidden="true" />
      <span class="ha-connector__label"
        >{tr("ui.serviceDetail.connector.label")}</span
      >
    </button>

    <div id={helpId} class="ha-connector__help" hidden={!open}>
      <p>{tr("ui.serviceDetail.connector.help")}</p>
      {#if status === "checkSetup"}
        <p>{tr("ui.serviceDetail.connector.checkAssist")}</p>
      {/if}
      {#if status === "on" || status === "confirmed" || status === "checkSetup"}
        <p>{tr("ui.serviceDetail.connector.checkMCP")}</p>
      {/if}
    </div>
    <p
      id={statusId}
      class="ha-connector__status"
      role="status"
      aria-live="polite"
    >
      {#if busy}
        <Loader2 class="ha-connector__spinner" size={14} aria-hidden="true" />
      {:else}
        <span class="ha-connector__dot" aria-hidden="true"></span>
      {/if}
      <span class="ha-connector__status-text">
        {#if refused && !busy}
          <span>{tr("ui.serviceDetail.connector.failed")}</span>
        {/if}
        {#if confirmedAt && (status === "confirmed" || status === "checkSetup")}
          <span
            >{tr(statusKeys.confirmed, {
              time: formatDateTime(confirmedAt, { timeStyle: "short" }),
            })}</span
          >
        {/if}
        {#if status !== "confirmed"}
          <span>{tr(statusKeys[status])}</span>
        {/if}
        {#if previous && (status === "uncertain" || status === "unreadable")}
          <span
            >{tr(
              previous === "on"
                ? "ui.serviceDetail.connector.lastOn"
                : "ui.serviceDetail.connector.lastOff",
            )}</span
          >
        {/if}
      </span>
    </p>

    {#if action}
      <button
        bind:this={actionEl}
        type="button"
        class="ha-connector__action"
        data-variant={action === "ensure" ? "primary" : "secondary"}
        data-testid="home-assistant-local-action"
        aria-disabled={blocked}
        aria-busy={busy}
        aria-describedby={statusId}
        onclick={onActionClick}
        onkeydown={onActionKeydown}>{tr(actionKeys[action])}</button
      >
    {/if}
  </div>
</div>

<style>
  .ha-connector {
    --ha-tone: var(--muted-foreground);
    container: local-home / inline-size;
    min-width: 0;
  }
  .ha-connector[data-tone="ok"] {
    --ha-tone: var(--success);
  }
  .ha-connector[data-tone="attention"] {
    --ha-tone: var(--warning);
  }
  .ha-connector[data-tone="problem"] {
    --ha-tone: var(--destructive);
  }

  .ha-connector__line {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.25rem 0.75rem;
    min-width: 0;
  }

  .ha-connector__disclosure {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    min-height: 44px;
    min-width: 44px;
    max-width: 100%;
    margin-inline-start: -0.5rem;
    padding-inline: 0.5rem;
    border: 0;
    border-radius: var(--radius);
    background: transparent;
    color: var(--foreground);
    font: inherit;
    font-size: 0.875rem;
    font-weight: 600;
    text-align: start;
    cursor: pointer;
    transition: background-color var(--kx-dur-fast, 120ms)
      var(--kx-ease-out, ease-out);
  }
  .ha-connector__disclosure:hover {
    background: var(--muted);
  }
  .ha-connector__disclosure :global(.ha-connector__info) {
    flex-shrink: 0;
    color: var(--muted-foreground);
  }
  .ha-connector__disclosure[aria-expanded="true"] :global(.ha-connector__info) {
    color: var(--primary);
  }
  .ha-connector__label {
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .ha-connector__status {
    display: flex;
    flex: 1 1 10rem;
    align-items: center;
    gap: 0.5rem;
    min-width: 0;
    min-height: 44px;
    margin: 0;
    font-size: 0.875rem;
    line-height: 1.35;
    color: var(--muted-foreground);
  }
  .ha-connector[data-tone="ok"] .ha-connector__status,
  .ha-connector[data-tone="attention"] .ha-connector__status,
  .ha-connector[data-tone="problem"] .ha-connector__status {
    color: var(--foreground);
  }
  .ha-connector__status-text {
    min-width: 0;
    overflow-wrap: anywhere;
  }
  .ha-connector__status-text > span {
    display: block;
  }
  .ha-connector__status-text > span + span {
    margin-block-start: 0.25rem;
  }
  .ha-connector__dot {
    flex-shrink: 0;
    width: 0.5rem;
    height: 0.5rem;
    border-radius: 9999px;
    background: var(--ha-tone);
  }
  .ha-connector__status :global(.ha-connector__spinner) {
    flex-shrink: 0;
    color: var(--muted-foreground);
    animation: ha-connector-spin 0.9s linear infinite;
  }

  .ha-connector__action {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-height: 44px;
    min-width: 44px;
    max-width: 100%;
    margin-inline-start: auto;
    padding-inline: 1rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--card);
    color: var(--foreground);
    font: inherit;
    font-size: 0.875rem;
    font-weight: 500;
    text-align: center;
    overflow-wrap: anywhere;
    cursor: pointer;
    transition:
      background-color var(--kx-dur-fast, 120ms) var(--kx-ease-out, ease-out),
      opacity var(--kx-dur-fast, 120ms) var(--kx-ease-out, ease-out);
  }
  .ha-connector__action[data-variant="primary"] {
    border-color: var(--primary);
    background: var(--primary);
    color: var(--primary-foreground);
  }
  .ha-connector__action:not([aria-disabled="true"]):hover {
    background: var(--muted);
  }
  .ha-connector__action[data-variant="primary"]:not(
      [aria-disabled="true"]
    ):hover {
    background: color-mix(in oklab, var(--primary) 88%, var(--foreground));
  }
  .ha-connector__action[aria-disabled="true"] {
    opacity: 0.55;
    cursor: not-allowed;
  }

  .ha-connector__disclosure:focus-visible,
  .ha-connector__action:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }

  .ha-connector__help {
    order: 4;
    flex: 1 1 100%;
    margin-block-start: 0.25rem;
    padding-inline-start: 1.5rem;
    font-size: 0.8125rem;
    line-height: 1.5;
    color: var(--muted-foreground);
    overflow-wrap: anywhere;
  }
  .ha-connector__help[hidden] {
    display: none;
  }
  .ha-connector__help p {
    max-width: 60ch;
    margin: 0;
  }
  .ha-connector__help p + p {
    margin-block-start: 0.5rem;
  }

  @container local-home (max-width: 36rem) {
    .ha-connector__line {
      display: grid;
      grid-template-columns: minmax(0, 1fr) auto;
      column-gap: 1rem;
      row-gap: 0;
    }
    .ha-connector__disclosure {
      justify-self: start;
    }
    .ha-connector__help {
      order: 0;
      grid-column: 1;
    }
    .ha-connector__status {
      min-height: 0;
      grid-column: 1;
    }
    .ha-connector__action {
      grid-column: 2;
      grid-row: 1 / span 2;
    }
  }

  @container local-home (max-width: 25rem) {
    .ha-connector__line {
      grid-template-columns: minmax(0, 1fr);
    }
    .ha-connector__action {
      grid-column: 1;
      grid-row: auto;
      margin-inline: 0;
      margin-block-start: 0.5rem;
    }
    .ha-connector__help {
      padding-inline-start: 0;
      margin-block: 0.125rem 0.625rem;
    }
  }

  @keyframes ha-connector-spin {
    to {
      transform: rotate(360deg);
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .ha-connector__status :global(.ha-connector__spinner) {
      animation: none;
    }
    .ha-connector__disclosure,
    .ha-connector__action {
      transition: none;
    }
  }
</style>
