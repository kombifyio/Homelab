<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  /**
   * FooterModern - THE CENTRAL, REUSABLE footer for all kombify tools
   *
   * This is the authoritative source for footer links and branding.
   * Use this component across all kombify applications.
   *
   * Variants:
   * - 'full': Logo + link grid + social icons (default)
   * - 'compact': Icon + copyright + essential links
   *
   * Configuration:
   * - logoStyle: 'dark' | 'light' | 'auto' (default: 'auto')
   * - showLogoSwitch: Toggle button for logo style (default: false)
   * - showProduct: Show product links section (default: true)
   * - showCompany: Show company links section (default: true)
   * - showLegal: Show legal links section (default: true). The legal links
   *   (Impressum/Privacy/Terms/Status) point at kombify.io and describe the
   *   SaaS operator, so a self-host/OSS deployment must pass `showLegal={false}`
   *   rather than rely on this default (KOMBIFY-LEGAL-STANDARD; Beads
   *   platform-7rni.10 D-71).
   *
   * Company Info: Kombiverse Labs
   * Address: Oppelner Str. 3A, 33098 Paderborn, Germany
   * Contact: support@kombify.io
   */
  import { Heart, SunMoon } from "@lucide/svelte";
  import GithubIcon from "#lib/icons/GithubIcon.svelte";
  import XIcon from "#lib/icons/XIcon.svelte";
  import { KOMBIFY_MAIN_WORDMARK } from "#lib/brand-assets.js";

  type Variant = "compact" | "full";
  type LogoStyle = "dark" | "light" | "auto";

  interface FooterLink {
    label: string;
    href: string;
    external?: boolean;
  }

  interface Props {
    variant?: Variant;
    logoStyle?: LogoStyle;
    showLogoSwitch?: boolean;
    showProduct?: boolean;
    showCompany?: boolean;
    showLegal?: boolean;
    apiVersion?: string;
    instanceId?: string;
    portalUrl?: string;
    docsUrl?: string;
    /** Reveal above the bottom edge without taking space from app content. */
    revealOnEdge?: boolean;
    class?: string;
  }

  let {
    variant = "compact",
    logoStyle = "auto",
    showLogoSwitch = false,
    showProduct = true,
    showCompany = true,
    showLegal = true,
    apiVersion = "",
    instanceId = "",
    portalUrl = "https://kombify.io",
    docsUrl = "https://docs.kombify.io",
    revealOnEdge = false,
    class: className = "",
  }: Props = $props();

  const currentYear = new Date().getFullYear();

  // Image fallback state
  let logoImageFailed = $state(false);
  let currentLogoStyle = $derived<LogoStyle>(logoStyle);

  function handleLogoError() {
    logoImageFailed = true;
  }

  function toggleLogoStyle() {
    if (currentLogoStyle === "dark") {
      currentLogoStyle = "light";
    } else {
      currentLogoStyle = "dark";
    }
  }

  function getLogoSrc(): string {
    return KOMBIFY_MAIN_WORDMARK;
  }

  // ═══════════════════════════════════════════════════════════════════════════
  // AUTHORITATIVE LINK DATA - Update here for all kombify tools
  // ═══════════════════════════════════════════════════════════════════════════

  /**
   * Product Links - kombify tools and features
   */
  let productLinks: FooterLink[] = $derived([
    { label: tr("ui.footerModern.features"), href: `${portalUrl}/features`, external: true },
    { label: tr("ui.footerModern.docs"), href: docsUrl, external: true },
  ]);

  let companyLinks: FooterLink[] = $derived([
    { label: tr("ui.footerModern.about"), href: `${portalUrl}/about`, external: true },
    { label: tr("ui.footerModern.contact"), href: "mailto:support@kombify.io", external: true },
  ]);

  let legalLinks: FooterLink[] = $derived([
    { label: "Impressum", href: `${portalUrl}/impressum`, external: true },
    { label: tr("ui.footerModern.privacy"), href: `${portalUrl}/privacy`, external: true },
    { label: tr("ui.footerModern.terms"), href: `${portalUrl}/terms`, external: true },
    { label: tr("ui.stacksId.status"), href: "https://status.kombify.io", external: true },
  ]);

  /**
   * Social Links - External profiles
   */
  const socialLinks = [
    { label: "GitHub", href: "https://github.com/kombiverse", icon: GithubIcon },
    { label: "Twitter", href: "https://twitter.com/kombify", icon: XIcon },
  ];

  // Helper to check if link is external
  function isExternal(link: FooterLink): boolean {
    return (
      link.external === true ||
      link.href.startsWith("http") ||
      link.href.startsWith("mailto:")
    );
  }
</script>

<div class:footer-reveal={revealOnEdge}>
  {#if revealOnEdge}
    <button
      type="button"
      class="footer-sensor"
      aria-label={tr("shell.footerLinks")}
    ></button>
  {/if}
{#if variant === "compact"}
  <!-- Compact Footer — footer plate role supplies the material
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
        <!-- Logo Icon + Copyright. Wraps instead of running off a narrow
             screen: version and instance id drop to the next line. -->
        <div class="flex min-w-0 flex-wrap items-center justify-center gap-x-2.5 gap-y-1 sm:justify-start">
          <a href={portalUrl} class="h-5 w-auto overflow-hidden shrink-0">
            {#if !logoImageFailed}
              <img
                src={getLogoSrc()}
                alt="kombify"
                class="w-auto h-full object-contain"
                onerror={handleLogoError}
              />
            {:else}
              <div
                class="flex h-full w-full items-center justify-center rounded-md bg-primary px-1 text-xs font-bold text-primary-foreground"
              >
                K
              </div>
            {/if}
          </a>
          <span class="text-xs text-muted-foreground">
            {tr("ui.footer.copyright", { year: currentYear })}
          </span>
          {#if apiVersion}
            <span
              data-testid="product-version-identity"
              class="text-[11px] text-muted-foreground/60 break-words">{apiVersion}</span
            >
          {/if}
          {#if instanceId}
            <span
              class="text-[11px] text-muted-foreground/60 font-mono break-all"
              title={tr("ui.footer.instanceTitle", { id: instanceId })}
              >{tr("ui.footer.instanceShort", { id: instanceId.slice(0, 8) })}</span
            >
          {/if}
        </div>

        <!-- Links + Socials -->
        <div class="flex min-w-0 flex-wrap items-center justify-center gap-x-4 gap-y-1.5">
          {#if showLegal}
            <nav
              class="flex flex-wrap items-center justify-center gap-x-3 gap-y-1 text-xs"
              aria-label={tr("shell.footerLinks")}
            >
              {#each legalLinks as link}
                <a
                  href={link.href}
                  target={isExternal(link) ? "_blank" : undefined}
                  rel={isExternal(link) ? "noopener noreferrer" : undefined}
                  class="text-muted-foreground hover:text-foreground transition-colors"
                >
                  {link.label}
                </a>
              {/each}
            </nav>
            <div class="h-3.5 w-px bg-border hidden sm:block"></div>
          {/if}
          <div class="flex items-center gap-1.5">
            {#each socialLinks as social}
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
{:else}
  <!-- Full Footer — footer plate role supplies the material (§7). -->
  <footer data-kx="footer plate" class="kx-footer-edge w-full {className}">
    <div class="max-w-6xl mx-auto px-4 sm:px-6">
      <!-- Main Footer Content -->
      <div class="py-10 grid grid-cols-2 md:grid-cols-5 gap-8">
        <!-- Logo + Description Column (spans 2 cols) -->
        <div class="col-span-2">
          <div class="flex items-center gap-3 mb-4">
            <a href={portalUrl} class="inline-flex items-center gap-3 group">
              <div
                class="w-auto h-12 rounded-xl overflow-hidden shrink-0 transition-transform group-hover:scale-105"
              >
                {#if !logoImageFailed}
                  <img
                    src={getLogoSrc()}
                    alt="kombify"
                    class="h-full w-auto object-contain"
                    onerror={handleLogoError}
                  />
                {:else}
                  <div
                    class="flex h-full w-12 items-center justify-center rounded-xl bg-primary text-lg font-bold text-primary-foreground"
                  >
                    K
                  </div>
                {/if}
              </div>
            </a>
            {#if showLogoSwitch}
              <button
                onclick={toggleLogoStyle}
                class="p-1.5 rounded-lg text-muted-foreground hover:text-foreground hover:bg-muted transition-all"
                title={tr("ui.footer.toggleLogoStyle", { style: currentLogoStyle })}
              >
                <SunMoon class="w-4 h-4" />
              </button>
            {/if}
          </div>
          <p
            class="text-sm text-muted-foreground max-w-xs mb-4 leading-relaxed"
          >
            {tr("ui.footer.tagline")}
          </p>
          <!-- Social Links -->
          <div class="flex items-center gap-2">
            {#each socialLinks as social}
              {@const Icon = social.icon}
              <a
                href={social.href}
                target="_blank"
                rel="noopener noreferrer"
                class="p-2 rounded-lg text-muted-foreground hover:text-foreground hover:bg-muted/50 transition-all"
                aria-label={social.label}
              >
                <Icon class="w-5 h-5" />
              </a>
            {/each}
          </div>
        </div>

        <!-- Product Links -->
        {#if showProduct}
          <div>
            <h3 class="text-sm font-semibold text-foreground mb-4">{tr("ui.footer.product")}</h3>
            <ul class="space-y-3">
              {#each productLinks as link}
                <li>
                  <a
                    href={link.href}
                    target={isExternal(link) ? "_blank" : undefined}
                    rel={isExternal(link) ? "noopener noreferrer" : undefined}
                    class="text-sm text-muted-foreground hover:text-foreground transition-colors inline-flex items-center gap-1"
                  >
                    {link.label}
                  </a>
                </li>
              {/each}
            </ul>
          </div>
        {/if}

        <!-- Company Links -->
        {#if showCompany}
          <div>
            <h3 class="text-sm font-semibold text-foreground mb-4">{tr("ui.footer.company")}</h3>
            <ul class="space-y-3">
              {#each companyLinks as link}
                <li>
                  <a
                    href={link.href}
                    target={isExternal(link) ? "_blank" : undefined}
                    rel={isExternal(link) ? "noopener noreferrer" : undefined}
                    class="text-sm text-muted-foreground hover:text-foreground transition-colors inline-flex items-center gap-2"
                  >
                    {link.label}
                  </a>
                </li>
              {/each}
            </ul>
          </div>
        {/if}

        <!-- Legal Links -->
        {#if showLegal}
          <div>
            <h3 class="text-sm font-semibold text-foreground mb-4">{tr("ui.footer.legal")}</h3>
            <ul class="space-y-3">
              {#each legalLinks as link}
                <li>
                  <a
                    href={link.href}
                    target={isExternal(link) ? "_blank" : undefined}
                    rel={isExternal(link) ? "noopener noreferrer" : undefined}
                    class="text-sm text-muted-foreground hover:text-foreground transition-colors"
                  >
                    {link.label}
                  </a>
                </li>
              {/each}
            </ul>
          </div>
        {/if}
      </div>

      <!-- Bottom Bar -->
      <div
        class="py-4 border-t border-border flex flex-col sm:flex-row items-center justify-between gap-4"
      >
        <p class="text-sm text-muted-foreground">
          {tr("ui.footer.copyrightTagline", { year: currentYear })}
          {#if apiVersion}
            <span
              data-testid="product-version-identity"
              class="text-muted-foreground/60">• {apiVersion}</span
            >
          {/if}
          {#if instanceId}
            <span
              class="text-muted-foreground/60 font-mono"
              title={tr("ui.footer.instanceTitle", { id: instanceId })}
              >• {tr("ui.footer.instanceShort", { id: instanceId.slice(0, 8) })}</span
            >
          {/if}
        </p>
        <p class="text-sm text-muted-foreground flex items-center gap-1.5">
          {tr("ui.footerModern.madeWith")} <Heart class="w-3.5 h-3.5 text-destructive fill-destructive" /> {tr("ui.footer.forHomelabCommunity")}
        </p>
      </div>
    </div>
  </footer>
{/if}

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
    transition: opacity 150ms ease, transform 150ms ease, visibility 150ms;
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
