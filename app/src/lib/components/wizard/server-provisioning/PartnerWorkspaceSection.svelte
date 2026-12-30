<script lang="ts">
  import { ArrowRight, ArrowUpRight } from "@lucide/svelte";
  import BrandLogoScope from "../../BrandLogoScope.svelte";
  import BrandLogoIcon from "../../BrandLogoIcon.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import { PARTNER_PROVIDERS } from "./provisioning-helpers.js";

  const source = useWizardField("server-selection");
  let {
    detailHeading = $bindable<HTMLElement | undefined>(),
    onSelectOwned,
  }: {
    detailHeading?: HTMLElement;
    onSelectOwned: () => void;
  } = $props();
</script>

<section
  class="path-details partner-workspace"
  aria-labelledby="node-path-heading"
  data-substep
>
  <div class="detail-heading" bind:this={detailHeading}>
    <h3 id="node-path-heading">{tr("wizard.server.partner.next")}</h3>
    {#if !source.invalid}<p>{tr("wizard.server.partner.hint")}</p>{/if}
  </div>
  <div class="partner-directory">
    {#each PARTNER_PROVIDERS as provider (provider.value)}
      <a href={provider.website} target="_blank" rel="noopener noreferrer"
        ><BrandLogoScope domain={provider.domain} logoUrl={provider.logoUrl}
          ><BrandLogoIcon
            class="h-9 w-9"
            fallbackLabel={provider.label}
          /></BrandLogoScope
        ><strong>{provider.label}</strong><span
          >{tr("wizard.server.partner.visit")}</span
        ><ArrowUpRight size={20} aria-hidden="true" /></a
      >
    {/each}
  </div>
  {#if source.invalid}
    <p id={source.errorId} role="alert">
      {tr("wizard.server.partner.hint")}
    </p>
  {/if}
  <button
    type="button"
    class="text-action"
    onclick={onSelectOwned}
    aria-describedby={source.describedBy()}
    >{tr("wizard.server.partner.ready")}<ArrowRight
      size={16}
      class="rtl:rotate-180"
      aria-hidden="true"
    /></button
  >
</section>

<style>
  .path-details {
    --substep-top: 26px;
    margin-top: 32px;
    padding-top: 28px;
    border-top: 1px solid var(--border);
  }
  .detail-heading {
    display: flex;
    flex-wrap: wrap;
    justify-content: space-between;
    align-items: center;
    gap: 14px 24px;
    scroll-margin-top: 110px;
    margin-bottom: 22px;
  }
  .detail-heading h3 {
    font-size: 20px;
    font-weight: 550;
    letter-spacing: -0.025em;
  }
  .text-action {
    display: inline-flex;
    align-items: center;
    gap: 9px;
    font-size: 12px;
    cursor: pointer;
    color: var(--primary);
  }
  .partner-workspace p[role="alert"] {
    color: var(--destructive);
    font-weight: 500;
    margin-block: 14px 8px;
  }
  .partner-workspace p {
    color: var(--muted-foreground);
    font-size: 13px;
    line-height: 1.7;
    max-width: 76ch;
    margin-top: 8px;
  }
  .partner-workspace .detail-heading {
    display: block;
  }
  .partner-directory {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 36px;
    margin-block: 22px;
  }
  .partner-directory a {
    display: flex;
    align-items: center;
    gap: 14px;
    padding-block: 18px;
    border-bottom: 1px solid var(--border);
  }
  .partner-directory strong {
    font-size: 17px;
    font-weight: 550;
  }
  .partner-directory a > span {
    margin-inline-start: auto;
    font-size: 12px;
    color: var(--muted-foreground);
  }
  .partner-directory a > :global(svg) {
    color: var(--primary);
  }
  button:focus-visible,
  a:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 5px;
  }
  @media (prefers-reduced-motion: reduce) {
    button {
      transition: none;
    }
  }
  @container node-sources (max-width: 700px) {
    .partner-directory {
      grid-template-columns: 1fr;
      gap: 0;
    }
  }
</style>
