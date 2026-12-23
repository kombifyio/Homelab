<script lang="ts">
  /**
   * The compact app footer: the kombify wordmark, the copyright with the
   * product version, the legal links and the social profiles.
   *
   * `showLegal` (default true): the legal links point at kombify.io and
   * describe the SaaS operator, so a self-host/OSS deployment passes
   * `showLegal={false}` rather than relying on this default
   * (KOMBIFY-LEGAL-STANDARD; Beads platform-7rni.10 D-71). The set follows the
   * shared footer: imprint, privacy, terms, the cookie section of the privacy
   * policy and status.
   *
   * `revealOnEdge`: the footer takes no layout height and glides up from the
   * bottom edge of the nearest positioned ancestor on hover or keyboard focus.
   */
  import { tr } from "#lib/i18n.svelte.js";
  import GithubIcon from "#lib/icons/GithubIcon.svelte";
  import XIcon from "#lib/icons/XIcon.svelte";
  import { KOMBIFY_MAIN_WORDMARK } from "#lib/brand-assets.js";

  interface FooterLink {
    label: string;
    href: string;
  }

  interface Props {
    showLegal?: boolean;
    apiVersion?: string;
    portalUrl?: string;
    /** Reveal above the bottom edge without taking space from app content. */
    revealOnEdge?: boolean;
    class?: string;
  }

  let {
    showLegal = true,
    apiVersion = "",
    portalUrl = "https://kombify.io",
    revealOnEdge = false,
    class: className = "",
  }: Props = $props();

  const currentYear = new Date().getFullYear();

  let logoImageFailed = $state(false);

  let legalLinks: FooterLink[] = $derived([
    { label: tr("ui.footerModern.impressum"), href: `${portalUrl}/impressum` },
    { label: tr("ui.footerModern.privacy"), href: `${portalUrl}/privacy` },
    { label: tr("ui.footerModern.terms"), href: `${portalUrl}/terms` },
    {
      label: tr("ui.footerModern.cookies"),
      href: `${portalUrl}/privacy#cookies`,
    },
    { label: tr("ui.stacksId.status"), href: "https://status.kombify.io" },
  ]);

  /** The profiles the shared kombify footer links. */
  const socialLinks = [
    { label: "GitHub", href: "https://github.com/kombiverse", icon: GithubIcon },
    { label: "Twitter", href: "https://twitter.com/kombify", icon: XIcon },
  ];
</script>

<div class:footer-reveal={revealOnEdge}>
  {#if revealOnEdge}
    <button
      type="button"
      class="footer-sensor"
      aria-label={tr("shell.footerLinks")}
    ></button>
  {/if}
  <!-- The footer plate role supplies the material
       (KOMBIFY-DESIGN-SYSTEM-STANDARD §7: nav chrome carries no color
       utilities of its own), so it follows finish and product accent. -->
  <footer data-kx="footer plate" class="kx-footer-edge w-full {className}">
    <div
      class="max-w-6xl mx-auto px-4 sm:px-6 py-2"
      data-testid="footer-compact"
    >
      <div
        class="flex flex-col sm:flex-row sm:flex-wrap items-center justify-between gap-x-4 gap-y-1.5"
      >
        <!-- Wordmark and copyright. Wraps instead of running off a narrow
             screen: the version drops to the next line. -->
        <div
          class="flex min-w-0 flex-wrap items-center justify-center gap-x-2.5 gap-y-1 sm:justify-start"
        >
          <a href={portalUrl} class="h-5 w-auto overflow-hidden shrink-0">
            {#if !logoImageFailed}
              <img
                src={KOMBIFY_MAIN_WORDMARK}
                alt="kombify"
                class="w-auto h-full object-contain"
                onerror={() => (logoImageFailed = true)}
              />
            {:else}
              <span class="text-xs font-semibold text-foreground">kombify</span>
            {/if}
          </a>
          <span class="text-xs text-muted-foreground">
            {tr("ui.footer.copyright", { year: currentYear })}
          </span>
          {#if apiVersion}
            <span
              data-testid="product-version-identity"
              class="text-[11px] text-muted-foreground/60 break-words"
              >{apiVersion}</span
            >
          {/if}
        </div>

        <div
          class="flex min-w-0 flex-wrap items-center justify-center gap-x-4 gap-y-1.5"
        >
          {#if showLegal}
            <nav
              class="flex flex-wrap items-center justify-center gap-x-3 gap-y-1 text-xs"
              aria-label={tr("shell.footerLinks")}
            >
              {#each legalLinks as link (link.href)}
                <a
                  href={link.href}
                  target="_blank"
                  rel="noopener noreferrer"
                  class="text-muted-foreground hover:text-foreground transition-colors"
                >
                  {link.label}
                </a>
              {/each}
            </nav>
            <div class="h-3.5 w-px bg-border hidden sm:block"></div>
          {/if}
          <div class="flex items-center gap-1.5">
            {#each socialLinks as social (social.href)}
              {@const Icon = social.icon}
              <a
                href={social.href}
                target="_blank"
                rel="noopener noreferrer"
                class="p-1 rounded-md text-muted-foreground hover:text-foreground hover:bg-muted transition-all"
                aria-label={social.label}
              >
                <Icon class="w-3.5 h-3.5" />
              </a>
            {/each}
          </div>
        </div>
      </div>
    </div>
  </footer>
</div>

<style>
  .footer-reveal {
    position: absolute;
    inset-inline: 0;
    bottom: 0;
    height: 0;
    z-index: 30;
    pointer-events: none;
  }
  .footer-sensor {
    position: absolute;
    inset-inline: 0;
    bottom: 0;
    height: 12px;
    padding: 0;
    border: 0;
    background: transparent;
    pointer-events: auto;
  }
  .footer-reveal footer {
    position: absolute;
    bottom: 0;
    visibility: hidden;
    opacity: 0;
    transform: translateY(0.5rem);
    box-shadow: 0 -6px 20px -6px rgb(0 0 0 / 0.12);
    transition:
      opacity 150ms ease,
      transform 150ms ease,
      visibility 150ms;
  }
  .footer-reveal:hover footer,
  .footer-reveal:focus-within footer {
    visibility: visible;
    opacity: 1;
    transform: translateY(0);
    pointer-events: auto;
  }
  @media (prefers-reduced-motion: reduce) {
    .footer-reveal footer {
      transition: none;
    }
  }
  /* Geometry only: the footer squares off and keeps the top hairline of the
   * plate rim (same treatment as the package FooterCompact). */
  footer.kx-footer-edge {
    border-radius: 0;
    border-width: 1px 0 0;
  }
</style>
