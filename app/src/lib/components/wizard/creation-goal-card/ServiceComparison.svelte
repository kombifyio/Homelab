<script lang="ts">
  import { Check, Info, Maximize2, ZoomIn, ZoomOut } from "@lucide/svelte";
  import { Dialog } from "@kombiverselabs/ui/primitives";
  import type { UseCaseCatalogComponent } from "#lib/api/useCaseCatalog.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { servicePreview } from "./service-preview.js";

  let {
    service,
    useCase,
    brief = false,
  }: {
    service: UseCaseCatalogComponent;
    useCase: string;
    brief?: boolean;
  } = $props();

  const view = $derived(servicePreview(useCase, service));
  let enlarged = $state(false);
  let zoomed = $state(false);
  let broken = $state<string>();
</script>

<div class="comparison" class:brief>
  {#if view.picture && broken !== view.picture.src}
    {@const shot = view.picture}
    {#snippet image()}
      <img
        src={shot.src}
        alt={shot.alt}
        decoding="async"
        onerror={() => (broken = shot.src)}
      />
    {/snippet}
    {#if brief}
      <div class="picture">{@render image()}</div>
    {:else}
      <button
        type="button"
        class="picture enlarge"
        aria-haspopup="dialog"
        aria-label={tr("wizard.appInfo.zoom", { app: service.name })}
        onclick={() => {
          // A phone-sized fit would just repeat the thumbnail.
          zoomed = window.matchMedia(
            "(max-width: 760px), (max-height: 480px)",
          ).matches;
          enlarged = true;
        }}
      >
        {@render image()}
        <span><Maximize2 size={16} aria-hidden="true" /></span>
      </button>
      {#if enlarged}
        <Dialog
          open
          class="service-magnifier"
          title={service.name}
          closeLabel={tr("ui.common.close")}
          onclose={() => (enlarged = false)}
        >
          {#snippet titleAside()}
            <button
              type="button"
              class="scale"
              aria-label={zoomed
                ? tr("wizard.appInfo.fit")
                : tr("wizard.appInfo.zoom", { app: service.name })}
              onclick={() => (zoomed = !zoomed)}
            >
              {#if zoomed}<ZoomOut size={18} aria-hidden="true" />
              {:else}<ZoomIn size={18} aria-hidden="true" />{/if}
            </button>
          {/snippet}
          <!-- The zoomed picture is a scroll region. Focus enables native
               keyboard panning without trapping arrow keys on the page. -->
          <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
          <div
            class="viewport"
            tabindex={zoomed ? 0 : undefined}
            role="region"
            aria-label={service.name}
          >
            <img class="enlarged" class:zoomed src={shot.src} alt={shot.alt} />
          </div>
        </Dialog>
      {/if}
    {/if}
  {/if}
  <p>{view.description}</p>
  {#if view.comparison}
    {@const points = view.comparison}
    <div class="points">
      <div>
        <strong>{tr("wizard.appInfo.strengths")}</strong>
        <ul>
          {#each [points.first, points.second] as point, index (index)}
            <li>
              <Check size={15} strokeWidth={2.2} aria-hidden="true" />{point}
            </li>
          {/each}
        </ul>
      </div>
      <div class="caveat">
        <strong>{tr("wizard.appInfo.limits")}</strong>
        <ul>
          <li><Info size={15} aria-hidden="true" />{points.caveat}</li>
        </ul>
      </div>
    </div>
  {/if}
  {#if !brief && view.picture && broken !== view.picture.src}
    {@const credit = view.picture.source}
    <p class="credit">
      {tr("wizard.appInfo.example")} ·
      <a href={credit.url} target="_blank" rel="noopener noreferrer"
        >{credit.by}</a
      >
      {#if credit.license}
        · <a href={credit.license} target="_blank" rel="noopener noreferrer"
          >{credit.terms}</a
        >
      {/if}
    </p>
  {/if}
</div>

<style>
  .comparison {
    display: grid;
    gap: 16px;
    container: comparison / inline-size;
    font-size: 15px;
    line-height: 1.5;
    overflow-wrap: anywhere;
    color: var(--foreground);
  }
  .brief {
    gap: 10px;
    font-size: 13px;
    line-height: 1.4;
  }
  p,
  ul {
    margin: 0;
    padding: 0;
  }
  .picture {
    display: grid;
    place-items: center;
    position: relative;
    border: 1px solid var(--border);
    border-radius: var(--radius-control, 10px);
    background: var(--muted);
    padding: 0;
    overflow: hidden;
  }
  .picture img {
    width: 100%;
    max-height: min(36dvh, 360px);
    object-fit: contain;
  }
  .brief .picture img {
    height: min(24dvh, 205px);
  }
  .enlarge {
    cursor: zoom-in;
  }
  .enlarge span {
    display: grid;
    place-items: center;
    position: absolute;
    bottom: 8px;
    inset-inline-end: 8px;
    width: 32px;
    height: 32px;
    color: var(--foreground);
    background: var(--card);
    border-radius: 50%;
    border: 1px solid var(--border);
  }
  :global(dialog.kx-dialog.service-magnifier) {
    width: min(1480px, calc(100vw - var(--kx-dialog-gutter-x)));
  }
  :global(dialog.service-magnifier .kx-dialog__body) {
    display: grid;
    overflow: hidden;
    margin-bottom: 0;
  }
  .scale {
    display: grid;
    place-items: center;
    width: 40px;
    height: 40px;
    border-radius: 50%;
    cursor: pointer;
    background: var(--muted);
    color: var(--foreground);
  }
  .viewport {
    overflow: auto;
    overscroll-behavior: contain;
    min-width: 0;
    min-height: 0;
  }
  .viewport:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: -2px;
  }
  .enlarged {
    display: block;
    width: auto;
    max-height: 78dvh;
    max-width: 100%;
    margin-inline: auto;
  }
  .enlarged.zoomed {
    width: min(200%, 1800px);
    max-height: none;
    max-width: none;
  }
  .points {
    display: grid;
    grid-template-columns: 1.15fr 1fr;
    gap: 14px;
    font-size: 14px;
  }
  .brief .points {
    font-size: 13px;
  }
  .points > div {
    display: grid;
    align-content: start;
    gap: 6px;
  }
  .points > .caveat {
    border-inline-start: 1px solid var(--border);
    padding-inline-start: 14px;
  }
  strong {
    font-weight: 650;
  }
  ul {
    display: grid;
    gap: 5px;
    list-style: none;
  }
  li {
    display: grid;
    grid-template-columns: 15px 1fr;
    gap: 6px;
  }
  li :global(svg) {
    color: var(--primary);
    margin-block-start: 0.15em;
  }
  .caveat li :global(svg) {
    color: var(--muted-foreground);
  }
  .credit {
    font-size: 12px;
    color: var(--muted-foreground);
  }
  a {
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  :is(button, a):focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 3px;
  }
  @container comparison (max-width: 340px) {
    .points {
      grid-template-columns: 1fr;
      gap: 12px;
    }
    .points > .caveat {
      padding-inline-start: 0;
      border: 0;
    }
  }
</style>
