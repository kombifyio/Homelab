<script lang="ts">
  /**
   * Product sidebar: package SidebarNav chrome plus Homelab header and the
   * shared UserMenu in the foot. While the person edits the navigation, the
   * edit mode stands in the rail's place.
   */
  import { page } from "$app/state";
  import {
    CONTENT_PANE_ID,
    START_PAGE_HREF,
    isStartPage,
  } from "#lib/navigation.js";
  import { railSections } from "#lib/rail/places.js";
  import { accountNavigation } from "#lib/stores/accountNavigation.svelte.js";
  import { toPackageNavGroups } from "./nav-items.js";
  import { features } from "#lib/stores/features.js";
  import NavigationEditor from "./NavigationEditor.svelte";
  import UserMenu from "./UserMenu.svelte";
  import HomelabBrandLogo from "#lib/components/HomelabBrandLogo.svelte";
  import GettingStartedPanel from "#lib/components/onboarding/GettingStartedPanel.svelte";
  import CompanionHeaderControl from "#lib/components/companion/CompanionHeaderControl.svelte";
  import { NotificationBell } from "#lib/components/open-core/index.js";
  import { hasCompanionBridge } from "#lib/client/companion-bridge.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import { ownerChannelOptions } from "#lib/notifications/owner-channel.js";
  import {
    SidebarNav as PackageSidebarNav,
    type NavGroup,
    type RailHeaderContext,
  } from "@kombiverselabs/ui/shell";

  interface Props {
    collapsed?: boolean;
    /**
     * Told the target fold state: a drag past the minimum folds, a drag out of
     * a folded rail, the brand on the start page and the toggle unfold.
     */
    onCollapsedChange?: (collapsed: boolean) => void;
    /**
     * Rail geometry. This wrapper is a pass-through: the layout owns the
     * width and its persistence, the package owns the drag interaction.
     * Omitting these from Props once meant the layout's values were silently
     * dropped here and the rail could not be resized at all.
     */
    width?: number;
    onResize?: (width: number) => void;
    onNavigate?: () => void;
    minWidth?: number;
    maxWidth?: number;
    /** Phone-width viewport: the rail also lists the phone-only entries. */
    phone?: boolean;
    class?: string;
  }

  let {
    collapsed = false,
    onCollapsedChange,
    width,
    onResize,
    onNavigate,
    minWidth,
    maxWidth,
    phone = false,
    class: className = "",
  }: Props = $props();
  // Fixed for the window's lifetime: true only in the Windows client.
  const desktopClient = hasCompanionBridge();

  const currentPath = $derived(page.url.pathname);
  const onStartPage = $derived(isStartPage(currentPath));
  // Entries that name a feature flag follow it: the rail re-evaluates when the
  // flags load, and the embedded tab bar filters through the same function.
  const packageGroups = $derived.by<NavGroup[]>(() => {
    void $features;
    return toPackageNavGroups(
      railSections(
        accountNavigation.current.navigation,
        features.isEnabled,
        phone,
      ),
      collapsed,
    );
  });

  /**
   * The rail head shows the elongated Homelab lockup (owner, 2026-10-04: the
   * tools keep their product logo; the interactive BrandMark is kombify Cloud
   * only for now). It keeps the rail standard's start-page rule: a pointer
   * click on the start page unfolds a folded rail instead of navigating; a
   * keyboard activation only does so for a folded rail and is otherwise the
   * plain link.
   */
  function expandFromBrand(event: MouseEvent, rail: RailHeaderContext) {
    if (!rail.isStartPage) return;
    if (event.defaultPrevented || event.button !== 0) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey)
      return;
    if (event.detail === 0 && !rail.collapsed) return;
    event.preventDefault();
    rail.expand();
  }
</script>

{#if accountNavigation.editing}
  <NavigationEditor {phone} {width} />
{:else}
  <PackageSidebarNav
    groups={packageGroups}
    {currentPath}
    {collapsed}
    {onCollapsedChange}
    {width}
    {onResize}
    {onNavigate}
    {minWidth}
    {maxWidth}
    isStartPage={onStartPage}
    resizeControls={CONTENT_PANE_ID}
    collapseLabel={tr("ui.layout.collapseSidebar")}
    expandLabel={tr("ui.layout.expandSidebar")}
    resizeLabel={tr("ui.layout.resizeSidebar")}
    collapsedValueLabel={tr("ui.layout.sidebarCollapsed")}
    class={className}
  >
    {#snippet header(rail)}
      <!-- The Companion control sits beside the brand, or under it in a folded
         rail. A phone has it in the top bar instead. Only the desktop client
         (its WebView bridge) shows it; the web app has no PC Companion. The
         homelab's name heads the start page, not the rail. -->
      <div
        class="flex {rail.collapsed
          ? 'flex-col items-center gap-2'
          : 'items-center gap-2'}"
      >
        <a
          href={START_PAGE_HREF}
          class="flex h-11 min-w-0 items-center {rail.collapsed
            ? 'w-full justify-center'
            : 'flex-1 gap-3'}"
          onclick={(event) => expandFromBrand(event, rail)}
        >
          {#if rail.collapsed}
            <HomelabBrandLogo
              collapsed
              class="h-10 w-10 shrink-0 object-contain"
            />
          {:else}
            <HomelabBrandLogo
              sizes="214px"
              class="h-10 w-auto max-w-full object-contain object-left"
            />
          {/if}
        </a>
        {#if !phone && desktopClient}
          <CompanionHeaderControl align="start" />
        {/if}
      </div>
    {/snippet}

    {#snippet onboarding(railCollapsed: boolean)}
      <!-- Phase two, and its only surface: progress lives where the user
         already looks. It is deliberately NOT also in the page content. -->
      <GettingStartedPanel collapsed={railCollapsed} />
    {/snippet}

    {#snippet notifications(railCollapsed: boolean)}
      <NotificationBell
        apiBase="/api/v1/notifications"
        variant="rail"
        label={railCollapsed ? undefined : tr("nav.notifications")}
        centerHref="/notifications"
        settingsHref="/settings?tab=notifications"
        locale={getLocale()}
        {...ownerChannelOptions()}
      />
    {/snippet}

    {#snippet footer()}
      <UserMenu placement={collapsed ? "right" : "up"} compact={collapsed} />
    {/snippet}
  </PackageSidebarNav>
{/if}
