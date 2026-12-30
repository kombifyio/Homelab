<script lang="ts">
  /**
   * SaaS embedded tabs: the package owns the compact tool navigation and the
   * Full App action. Cloud owns account and site-level navigation around it.
   */
  import { page } from "$app/state";
  import { embeddedSections } from "./embedded-sections.svelte.js";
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
  const sections = embeddedSections();
  const packageItems = $derived<NavItem[]>(toPackageNavItems(sections()));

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
  class="embedded-tabs {className}"
></PackageInlineTabNav>

<style>
  /* A person's own names can be long: a tab cuts its name, and tabs that do
     not fit scroll instead of running under "Full app", as on a phone. */
  :global(.embedded-tabs nav) {
    min-width: 0;
    margin-inline: -0.25rem;
    padding-inline: 0.25rem;
    overflow-x: auto;
    scrollbar-width: none;
  }
  :global(.embedded-tabs .inline-tab-nav__link > span) {
    max-width: 13rem;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
</style>
