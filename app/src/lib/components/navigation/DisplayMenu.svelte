<script lang="ts">
  /**
   * The account pane's one display entry, as in Cloud's account menu: a menu
   * row that opens appearance and language beside the pane, so the language
   * list never has to fit into the pane itself.
   */
  import { onMount } from "svelte";
  import { Check, ChevronRight, Clock, Moon, Sun } from "@lucide/svelte";
  import {
    getAvailableLocales,
    getLocale,
    isLocale,
    setLocale,
    tr,
  } from "#lib/i18n.svelte.js";
  import { theme } from "#lib/stores/theme.js";

  let root: HTMLElement | undefined = $state();
  let pinned = $state(false);
  let hovered = $state(false);
  let closeTimer: ReturnType<typeof setTimeout> | undefined;

  const preferenceStore = theme.preference;
  const open = $derived(pinned || hovered);
  const preference = $derived($preferenceStore);
  const automatic = $derived(preference === null || preference === "system");
  const AppearanceGlyph = $derived(
    preference === "light" ? Sun : preference === "dark" ? Moon : Clock,
  );
  const locale = $derived(getLocale());
  const locales = getAvailableLocales();
  const localeCode = (code: string) => code.split("-")[0]!.toUpperCase();

  onMount(() => () => clearTimeout(closeTimer));

  function enter(event: PointerEvent) {
    if (event.pointerType !== "mouse") return;
    clearTimeout(closeTimer);
    hovered = true;
  }

  function leave(event: PointerEvent) {
    if (event.pointerType !== "mouse") return;
    clearTimeout(closeTimer);
    closeTimer = setTimeout(() => (hovered = false), 220);
  }

  function close() {
    pinned = false;
    hovered = false;
  }
</script>

<svelte:window
  onpointerdown={(event) => {
    if (
      open &&
      root &&
      event.target instanceof Node &&
      !root.contains(event.target)
    )
      close();
  }}
  onkeydown={(event) => {
    if (event.key === "Escape" && open) {
      close();
      root?.querySelector<HTMLElement>("button")?.focus();
    }
  }}
/>

<!-- Hover only adds a mouse shortcut; the button opens the panel for touch and keyboard. -->
<!-- svelte-ignore a11y_no_static_element_interactions -->
<div
  class="display-menu"
  bind:this={root}
  onpointerenter={enter}
  onpointerleave={leave}
>
  <button
    type="button"
    class="display-row"
    data-kx="menu-item"
    data-testid="account-display"
    aria-haspopup="dialog"
    aria-expanded={open}
    onclick={() => (pinned = !pinned)}
  >
    <AppearanceGlyph size={16} aria-hidden="true" />
    <span class="display-row__label">{tr("accountMenu.display")}</span>
    <span class="code" lang="en" aria-hidden="true">{localeCode(locale)}</span>
    <ChevronRight size={14} class="rtl:rotate-180" aria-hidden="true" />
  </button>

  {#if open}
    <div
      class="panel"
      role="dialog"
      aria-label={tr("accountMenu.display")}
      data-testid="account-display-panel"
    >
      <div class="columns">
        <div role="group" aria-label={tr("accountMenu.appearance")}>
          <p class="heading">{tr("accountMenu.appearance")}</p>
          <button
            type="button"
            aria-pressed={automatic}
            onclick={() => theme.followDefaultTheme()}
          >
            <Clock size={18} aria-hidden="true" />
            <span>{tr("accountMenu.automatic")}</span>
            {#if automatic}<Check size={16} aria-hidden="true" />{/if}
          </button>
          <button
            type="button"
            aria-pressed={preference === "light"}
            onclick={() => theme.set("light")}
          >
            <Sun size={18} aria-hidden="true" />
            <span>{tr("appearance.light")}</span>
            {#if preference === "light"}<Check size={16} aria-hidden="true" />{/if}
          </button>
          <button
            type="button"
            aria-pressed={preference === "dark"}
            onclick={() => theme.set("dark")}
          >
            <Moon size={18} aria-hidden="true" />
            <span>{tr("appearance.dark")}</span>
            {#if preference === "dark"}<Check size={16} aria-hidden="true" />{/if}
          </button>
        </div>

        <div role="group" aria-label={tr("settings.language")}>
          <p class="heading">{tr("settings.language")}</p>
          {#each locales as option (option.code)}
            <button
              type="button"
              lang={option.code}
              aria-pressed={option.code === locale}
              onclick={() => {
                if (isLocale(option.code)) setLocale(option.code);
              }}
            >
              <span class="code" aria-hidden="true"
                >{localeCode(option.code)}</span
              >
              <span>{option.name}</span>
              {#if option.code === locale}<Check
                  size={16}
                  aria-hidden="true"
                />{/if}
            </button>
          {/each}
        </div>
      </div>
    </div>
  {/if}
</div>

<style>
  .display-menu {
    position: relative;
  }
  .code {
    font-size: 0.8125rem;
    font-weight: 700;
    letter-spacing: 0.02em;
    line-height: 1;
  }
  /* The pane's own row geometry; the panel opens beside the pane, level with
   * the row, like a submenu. */
  .display-row {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    inline-size: 100%;
    border-radius: 8px;
    padding: 0.5rem 0.65rem;
    font-size: 0.85rem;
    text-align: start;
    cursor: pointer;
  }
  .display-row__label {
    flex: 1;
    min-inline-size: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .display-row .code,
  .display-row :global(svg:last-child) {
    color: var(--muted-foreground);
  }
  .panel {
    position: absolute;
    inset-block: auto -6px;
    inset-inline: calc(100% + 14px) auto;
    z-index: 50;
    inline-size: min(400px, calc(100vw - 24px));
    max-block-size: calc(100dvh - 24px);
    overflow-y: auto;
    padding: 8px;
    border: 1px solid var(--border);
    border-radius: 14px;
    background: var(--card);
    color: var(--foreground);
    box-shadow: 0 12px 36px rgb(0 0 0 / 0.16);
  }
  .columns {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 4px;
  }
  .heading {
    margin: 6px 12px 4px;
    font-size: 11px;
    font-weight: 600;
    letter-spacing: 0.06em;
    text-transform: uppercase;
    color: var(--muted-foreground);
  }
  .panel button {
    display: flex;
    align-items: center;
    gap: 10px;
    inline-size: 100%;
    min-block-size: 44px;
    padding: 10px 12px;
    border-radius: 8px;
    color: inherit;
    text-align: start;
    font-size: 14px;
    cursor: pointer;
  }
  .panel button span:not(.code) {
    flex: 1;
  }
  .panel button .code {
    inline-size: 1.5rem;
    color: var(--muted-foreground);
  }
  .panel button:hover,
  .panel button[aria-pressed="true"] {
    background: var(--muted);
  }
  .panel button[aria-pressed="true"] {
    font-weight: 600;
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  /* No room beside the account pane: the panel opens above the row instead,
   * as wide as the pane, one column. */
  @media (max-width: 720px) {
    .panel {
      inset-block: auto calc(100% + 8px);
      inset-inline: 0;
      inline-size: auto;
      max-block-size: min(60dvh, 420px);
    }
    .columns {
      grid-template-columns: minmax(0, 1fr);
    }
  }
</style>
