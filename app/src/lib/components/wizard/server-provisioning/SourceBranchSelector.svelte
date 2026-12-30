<script lang="ts">
  import { ArrowRight, Cloud, Laptop } from "@lucide/svelte";
  import InfoTip from "../InfoTip.svelte";
  import { NODE_GUIDES } from "#lib/docs-links.js";
  import { tr } from "#lib/i18n.svelte.js";
  import type { ProvisioningBranch } from "./provisioning-helpers.js";

  let {
    branch,
    onSelectBranch,
  }: {
    branch: ProvisioningBranch;
    onSelectBranch: (value: ProvisioningBranch) => void;
  } = $props();
</script>

<div
  class="branch-choices"
  role="group"
  aria-label={tr("wizard.server.branch.question")}
>
  <div class="branch-choice">
    <button
      type="button"
      aria-pressed={branch === "owned"}
      onclick={() => onSelectBranch("owned")}
      data-testid="server-branch-owned"
    >
      <Laptop size={24} strokeWidth={1.5} aria-hidden="true" />
      <span
        ><strong>{tr("wizard.server.owned.title")}</strong><small
          >{tr("wizard.server.owned.subtitle")}</small
        ></span
      >
      <ArrowRight
        class="branch-arrow rtl:rotate-180"
        size={21}
        aria-hidden="true"
      />
    </button>
    <InfoTip
      topic={tr("wizard.server.owned.title")}
      text={tr("wizard.tip.owned")}
      docs={NODE_GUIDES.sources}
      placement="corner"
    />
  </div>
  <div class="branch-choice">
    <button
      type="button"
      aria-pressed={branch === "new"}
      onclick={() => onSelectBranch("new")}
      data-testid="server-branch-new"
    >
      <Cloud size={25} strokeWidth={1.5} aria-hidden="true" />
      <span
        ><strong>{tr("wizard.server.new.title")}</strong><small
          >{tr("wizard.server.new.subtitle")}</small
        ></span
      >
      <ArrowRight
        class="branch-arrow rtl:rotate-180"
        size={21}
        aria-hidden="true"
      />
    </button>
    <InfoTip
      topic={tr("wizard.server.new.title")}
      text={tr("wizard.tip.new")}
      docs={NODE_GUIDES.managed}
      placement="corner"
    />
  </div>
</div>

<svg
  class="decision-path"
  viewBox="0 0 1000 48"
  fill="none"
  preserveAspectRatio="none"
  aria-hidden="true"
  focusable="false"
>
  <path
    d={branch === "owned"
      ? "M250 0C250 25 500 4 500 24"
      : "M750 0C750 25 500 4 500 24"}
  />
  <path d="M250 46C250 21 500 45 500 24C500 45 750 21 750 46" />
  <circle cx="250" cy="46" r="2.5" /><circle cx="750" cy="46" r="2.5" />
</svg>

<style>
  .branch-choices {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 36px;
    margin-top: 10px;
  }
  .branch-choice {
    position: relative;
    display: grid;
    --info-tip-top: 16px;
    --info-tip-end: 30px;
  }
  .branch-choices button > span {
    padding-inline-end: 26px;
  }
  .branch-choices button {
    display: flex;
    align-items: center;
    gap: 16px;
    text-align: start;
    padding: 18px 4px 20px;
    border-bottom: 2px solid var(--border);
    cursor: pointer;
    transition:
      color 180ms,
      border-color 180ms;
    color: var(--muted-foreground);
  }
  .branch-choices button[aria-pressed="true"] {
    color: var(--foreground);
    border-color: var(--primary);
  }
  .branch-choices button > :global(svg:first-child) {
    color: var(--primary);
  }
  .branch-choices button span {
    flex: 1;
  }
  .branch-choices strong {
    display: block;
    font-size: clamp(18px, 2cqi, 24px);
    font-weight: 550;
    letter-spacing: -0.025em;
  }
  .branch-choices small {
    display: block;
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.6;
    margin-top: 6px;
  }
  .branch-choices :global(.branch-arrow) {
    transition: transform 180ms;
  }
  .branch-choices button[aria-pressed="true"] :global(.branch-arrow) {
    transform: rotate(90deg);
    color: var(--primary);
  }
  :global([dir="rtl"])
    .branch-choices
    button[aria-pressed="true"]
    :global(.branch-arrow) {
    transform: rotate(-90deg);
  }
  .decision-path {
    width: 100%;
    height: 46px;
    display: block;
    color: var(--primary);
    opacity: 0.45;
  }
  .decision-path path {
    stroke: currentColor;
    stroke-width: 1.25;
    vector-effect: non-scaling-stroke;
  }
  .decision-path circle {
    fill: currentColor;
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 5px;
  }
  @media (prefers-reduced-motion: reduce) {
    button,
    .branch-choices :global(.branch-arrow) {
      transition: none;
    }
  }
  @container node-sources (max-width: 700px) {
    .branch-choices {
      gap: 22px;
    }
    .branch-choices button {
      align-items: flex-start;
      gap: 9px;
    }
    .branch-choices :global(.branch-arrow) {
      display: none;
    }
    .branch-choice {
      --info-tip-end: 0px;
    }
  }
  @container node-sources (max-width: 420px) {
    .branch-choices button > :global(svg:first-child) {
      display: none;
    }
    .branch-choices strong {
      font-size: 16px;
    }
    .branch-choices small {
      font-size: 11px;
    }
    .decision-path {
      height: 26px;
    }
  }
</style>
