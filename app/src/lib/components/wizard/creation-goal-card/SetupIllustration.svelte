<script lang="ts">
  import type { Component } from "svelte";
  import { brandDomainForTool, distinctToolLogos } from "#lib/brand-logo.js";
  import BrandLogoIcon from "../../BrandLogoIcon.svelte";
  import BrandLogoScope from "../../BrandLogoScope.svelte";
  import { choiceGlyph, optionalExplanation } from "./setup-illustrations.js";

  export interface ChoiceAppBadge {
    id: string;
    name: string;
  }

  // The card, not the drawing, carries the name and checked state.
  // Unlocked application logos dock cleanly on the illustration corner so
  // users can recognize both the everyday task and the real app(s) behind it.
  let {
    id,
    described = false,
    mark: Mark,
    apps = [],
  }: {
    id: string;
    described?: boolean;
    mark?: Component<{ size?: number }>;
    apps?: ChoiceAppBadge[];
  } = $props();

  const Glyph = $derived(choiceGlyph(id));
  const optional = $derived(
    (described && optionalExplanation(id)) || undefined,
  );
  const badges = $derived(
    distinctToolLogos(apps, apps[0]?.id ?? "").slice(0, 2),
  );
</script>

{#if Mark}
  <span class="contents" data-optional={optional}><Mark size={26} /></span>
{:else}
  <span class="setup-visual" data-picture={id} data-optional={optional}>
    <svg
      class="setup-picture"
      aria-hidden="true"
      focusable="false"
      viewBox="0 0 72 48"
      fill="none"
      stroke="currentColor"
      stroke-width="2"
      stroke-linecap="round"
      stroke-linejoin="round"
    >
      <path
        class="soft"
        d="M5 26C3 14 15 3 35 3s32 8 32 21S55 45 38 45 8 40 5 26Z"
      />
      {#snippet album()}
        <rect class="paper" x="14" y="12" width="40" height="28" rx="4" />
        <circle class="accent" cx="44" cy="20" r="3" />
        <path class="accent" d="m18 35 10-12 8 9 5-5 8 8Z" />
      {/snippet}
      {#snippet server()}
        <rect class="paper" x="15" y="10" width="42" height="28" rx="5" />
        <path d="M15 24h42M30 17h17M30 31h17" />
        <circle class="accent" cx="23" cy="17" r="2.4" />
        <circle class="accent" cx="23" cy="31" r="2.4" />
      {/snippet}
      {#snippet robot()}
        <path d="M34 14V9M13 21h-5v7h5m42-7h5v7h-5" />
        <circle class="accent" cx="34" cy="7" r="3" />
        <rect class="paper" x="13" y="13" width="42" height="25" rx="9" />
        <path d="M26 23v1m16-1v1" stroke-width="3.5" />
        <path d="M29 29q5 5 10 0" />
      {/snippet}
      {#if id === "office"}
        <rect class="paper" x="8" y="8" width="44" height="32" rx="5" />
        <path d="M8 16h44M14 12h.2m4 0h.2m4 0h.2M28 22h15m-15 6h12m-25 6h18" />
        <rect class="accent" x="14" y="21" width="9" height="8" rx="1.5" />
        <path class="accent" d="M39 42l2-8 18-18 6 6-18 18Z" />
        <path class="paper" d="m41 34 6 6-8 2Zm14-14 4-4 6 6-4 4Z" />
      {:else if id === "archive" || id === "document-parsing"}
        <path class="paper" d="M12 34V8h23l7 7v19Z" />
        <path d="M35 8v7h7M18 16h10m-10 5h16" />
        <path class="paper" d="M8 26h13l4 4h22l-3 11H11Z" />
        <circle class="accent" cx="49" cy="23" r="11" />
        <path d="m57 31 8 9M44 21q1-4 5-4" stroke-width="3" />
      {:else if id === "paperless-ngx"}
        <path class="paper" d="M17 6h24l10 10v26H17Z" />
        <path d="M41 6v10h10M23 15h9m-9 7h20M23 29h15m-15 7h10" />
        <path class="accent" d="M7 19h53v6H7Z" />
        <path d="M9 10V7h4M55 7h4v3M9 34v3h4m42 0h4v-3" />
      {:else if id === "papra"}
        <path class="paper" d="M12 37V10h17l4 4h26v23Z" />
        <g transform="rotate(10 40 22)">
          <rect class="paper" x="30" y="6" width="23" height="27" rx="2" />
          <path d="M35 12h12m-12 5h9" />
        </g>
        <path class="accent" d="M9 21h54l-5 19H14Z" />
        <rect class="paper" x="28" y="26" width="16" height="7" rx="2" />
      {:else if id === "machine-learning"}
        <path d="M12 17V6h12m24 0h12v11m0 14v11H48m-24 0H12V31" />
        <circle class="paper" cx="36" cy="24" r="16" />
        <path d="M30 22v2m12-2v2m-11 5q5 5 10 0" />
        <path class="accent" d="M21 19q3-12 15-12t16 13q-10 0-15-6-4 5-16 5Z" />
      {:else if id === "public-sharing"}
        <g transform="translate(-5 -3)">{@render album()}</g>
        <g transform="rotate(-35 49 32)">
          <rect class="paper" x="32" y="26" width="16" height="12" rx="6" />
          <rect class="accent" x="50" y="26" width="16" height="12" rx="6" />
          <path d="M42 32h14" stroke-width="3" />
        </g>
      {:else if id === "family"}
        <path
          class="paper"
          d="M9 40V29a10 10 0 0 1 20 0v11m14 0V29a10 10 0 0 1 20 0v11Z"
        />
        <circle class="paper" cx="19" cy="14" r="7" />
        <circle class="paper" cx="53" cy="14" r="7" />
        <path class="accent" d="M26 40v-3a10 10 0 0 1 20 0v3Z" />
        <circle class="paper" cx="36" cy="22" r="5.5" />
        <path class="accent" d="M36 13c-15-9-3-13 0-9 4-4 15 0 0 9Z" />
        <path d="M6 40h60" />
      {:else if id === "just-me"}
        <g transform="translate(7 -2) rotate(6 38 25)">{@render album()}</g>
        <path class="paper" d="M8 41v-4a14 14 0 0 1 28 0v4Z" />
        <circle class="paper" cx="22" cy="18" r="9" />
      {:else if id === "big-library" || id === "creative-studio" || id === "image-video"}
        <g transform="rotate(-11 28 21) translate(-5 -6)">{@render album()}</g>
        <g transform="translate(6 1)">{@render album()}</g>
        {#if id === "creative-studio" || id === "image-video"}
          <path
            class="accent"
            d="M57 4q0 10 10 11-10 1-10 11-1-10-11-11 10-1 11-11Z"
          />
        {/if}
      {:else if id === "private-encrypted"}
        <g transform="translate(-5 -3)">{@render album()}</g>
        <path class="paper" d="M46 26v-6a7 7 0 0 1 14 0v6Z" />
        <rect class="accent" x="42" y="24" width="22" height="17" rx="3" />
        <path d="M53 30v5" stroke-width="3" />
      {:else if id === "kiosk"}
        <path d="M36 38v5m-9 0h18" />
        <rect class="paper" x="8" y="7" width="56" height="30" rx="4" />
        <path class="accent" d="m15 31 13-14 9 10 6-6 10 10Z" />
        <circle cx="51" cy="15" r="3" />
      {:else if id === "immich-lite"}
        <rect class="paper" x="14" y="14" width="44" height="22" rx="6" />
        <path d="M20 20h17m-17 5h9m-8 11v3m30-3v3" />
        <circle class="accent" cx="49" cy="25" r="4" />
      {:else if id === "kit-storage" || id === "local-ai" || id === "local"}
        {@render server()}
        {#if id === "local-ai" || id === "local"}
          <g transform="translate(33 17) scale(.56)">{@render robot()}</g>
        {/if}
      {:else if id === "external"}
        <path
          class="paper"
          d="M21 37h31a10 10 0 0 0 2-19.8A13 13 0 0 0 28.5 14a11 11 0 0 0-7.5 23Z"
        />
        <path class="accent" d="M32 28h14m-5-5 5 5-5 5" />
      {:else if id === "web-search"}
        <circle class="paper" cx="31" cy="24" r="15" />
        <ellipse cx="31" cy="24" rx="7" ry="15" />
        <path d="M16 24h30M19 16h24M19 32h24" />
        <circle class="accent" cx="50" cy="27" r="9" />
        <path d="m57 34 6 6" stroke-width="3" />
      {:else if id === "dedicated-disk"}
        <g transform="rotate(-10 36 24)">
          <rect class="paper" x="20" y="5" width="32" height="38" rx="4" />
          <circle class="accent" cx="36" cy="22" r="12" />
          <circle class="paper" cx="36" cy="22" r="3" />
          <path class="paper" d="m46 38-1-14-6 10Z" />
          <path d="M25 38h7" />
        </g>
      {:else if ["low", "standard", "high", "small", "medium", "large"].includes(id)}
        {@const count =
          id === "high" || id === "large"
            ? 3
            : id === "standard" || id === "medium"
              ? 2
              : 1}
        {#each [0, 1, 2] as row (row)}
          <g transform={`translate(0 ${-row * 12})`}>
            <rect
              class={row < count ? "accent" : "paper"}
              x="16"
              y="31"
              width="40"
              height="10"
              rx="3"
            />
            <path d="M22 36h.4m5 0h.4M40 36h10" />
          </g>
        {/each}
      {:else if id === "private-chat"}
        <path
          class="paper"
          d="M14 8h34q5 0 5 5v16q0 5-5 5H27L15 41v-7q-6 0-6-5V13q0-5 5-5Z"
        />
        <path d="M17 17h25m-25 7h15m14 1v-5a6 6 0 0 1 12 0v5" />
        <rect class="accent" x="42" y="24" width="20" height="16" rx="3" />
        <path d="M52 30v4" stroke-width="3" />
      {:else if id === "personal-assistant" || id === "assistant"}
        {@render robot()}
        <path class="accent" d="M43 43l2-8 16-17 6 6-17 17Z" />
        <path d="m57 22 6 6" />
      {:else if id === "agent-teams" || id === "agent-control-plane"}
        <g transform="translate(0 1) scale(.63)">{@render robot()}</g>
        <g transform="translate(29 1) scale(.63)">{@render robot()}</g>
        <g transform="translate(12 14) scale(.71)">{@render robot()}</g>
      {:else if id === "ci-workflows"}
        <rect class="paper" x="10" y="9" width="52" height="30" rx="5" />
        <path d="M10 17h52M16 13h.2m4 0h.2m4 0h.2" />
        <circle class="accent" cx="23" cy="28" r="5" />
        <path d="M28 28h11" />
        <circle class="accent" cx="46" cy="28" r="5" />
        <path d="m44 28 1.5 1.5 3-3" />
      {:else if id === "agent-orchestrator"}
        <rect class="paper" x="11" y="9" width="38" height="28" rx="5" />
        <path d="M11 17h38M17 24l4 3-4 3m8 0h11" />
        <g transform="translate(33 17) scale(.56)">{@render robot()}</g>
      {:else if id === "agent-harness"}
        <rect class="paper" x="13" y="8" width="46" height="32" rx="6" />
        <path class="accent" d="M22 18h28v14H22Z" />
        <path d="M27 25l4 3-4 3m8 0h8" />
        <path d="M9 17v14m54-14v14" />
      {:else}
        <circle class="paper" cx="36" cy="24" r="19" />
        <g transform="translate(23 11)">
          <Glyph size={26} strokeWidth={1.75} aria-hidden="true" />
        </g>
        <circle class="accent" cx="52" cy="36" r="4" />
      {/if}
    </svg>
    {#if badges.length > 0}
      <span class="setup-app-dock" aria-hidden="true">
        {#each badges as app (app.id)}
          <span class="setup-app-badge" title={app.name}>
            <BrandLogoScope domain={brandDomainForTool(app.id, app.name)}>
              <BrandLogoIcon class="h-3.5 w-3.5" fallbackLabel={app.name} />
            </BrandLogoScope>
          </span>
        {/each}
      </span>
    {/if}
  </span>
{/if}

<style>
  .setup-visual {
    position: relative;
    display: block;
    width: 100%;
  }
  .setup-picture {
    display: block;
    width: 100%;
    height: auto;
    color: var(--foreground);
  }
  .setup-app-dock {
    position: absolute;
    inset-block-end: -4px;
    inset-inline-end: -4px;
    display: inline-flex;
    align-items: center;
    gap: 2px;
    padding: 2px;
    border-radius: 8px;
    border: 1px solid var(--border);
    background: var(--card);
    box-shadow: 0 1px 3px
      color-mix(in oklab, var(--foreground) 12%, transparent);
  }
  .setup-app-badge {
    display: grid;
    place-items: center;
    width: 20px;
    height: 20px;
    border-radius: 5px;
    overflow: hidden;
    background: var(--background);
    font-size: 9px;
    line-height: 1;
  }
  .soft {
    fill: color-mix(in oklab, var(--primary) 16%, var(--card));
    stroke: none;
  }
  .paper {
    fill: var(--card);
  }
  .accent {
    fill: color-mix(in oklab, var(--primary) 62%, var(--card));
  }
</style>
