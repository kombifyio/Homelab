<script lang="ts">
  /**
   * SaaS embedded tabs: the package owns the compact tool navigation and the
   * Full App action. Cloud owns account and site-level navigation around it.
   */
  import { page } from "$app/state";
  import { MediaQuery } from "svelte/reactivity";
  import { embeddedNavItems, visibleNavItems } from "#lib/navigation.js";
  import { features } from "#lib/stores/features.js";
  import { toPackageNavItems } from "./nav-items.js";
  import { HOST_NAVIGATION_QUERY } from "#lib/embedded-navigation.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    InlineTabNav as PackageInlineTabNav,
    type NavItem,
  } from "@kombiverselabs/ui/shell";

  interface Props {
    onOpenFullApp?: () => void;
    apiVersion?: string;
    class?: string;
  }

  let { onOpenFullApp, class: className = "" }: Props = $props();
  const currentPath = $derived(page.url.pathname);
  // Phone-only entries (Apps) follow the same 48rem breakpoint as the rail.
  const phone = new MediaQuery("max-width: 47.99rem");

  const packageItems = $derived.by<NavItem[]>(() => {
    void $features;
    return toPackageNavItems(
      visibleNavItems(
        embeddedNavItems,
        (feature) => features.isEnabled(feature),
        phone.current,
      ),
    );
  });

  function handleOpenFullApp() {
    if (onOpenFullApp) {
      onOpenFullApp();
      return;
    }
    const url = new URL(window.location.href);
    url.searchParams.delete("embedded");
    url.searchParams.delete(HOST_NAVIGATION_QUERY);
    window.open(url.toString(), "_blank");
  }
</script>

<PackageInlineTabNav
  items={packageItems}
  {currentPath}
  onOpenFullApp={handleOpenFullApp}
  fullAppLabel={tr("nav.fullApp")}
  class={className}
></PackageInlineTabNav>
