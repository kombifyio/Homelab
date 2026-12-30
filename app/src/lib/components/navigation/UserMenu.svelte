<script lang="ts">
  /**
   * The account pane, as Cloud's: the person, Settings, the way to change the
   * navigation, this app's client
   * downloads (the rows of the header's download icon), the display row and
   * Sign out. Everything else lives in Settings.
   */
  import { AccountMenu, type AccountMenuItem } from "@kombiverselabs/ui/shell";
  import { Download, PanelLeftDashed, Settings } from "@lucide/svelte";
  import {
    startClientDownload,
    windowsClientDownload,
  } from "#lib/client/client-download.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { accountNavigation } from "#lib/stores/accountNavigation.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { isSaaSEmbedded } from "#lib/stores/deploymentMode.js";
  import { SETTINGS_HREF } from "#lib/navigation.js";
  import { personName } from "#lib/person-name.js";
  import DisplayMenu from "./DisplayMenu.svelte";

  let {
    placement = "up",
    compact = false,
    class: className = "",
  }: {
    placement?: "up" | "down" | "right";
    compact?: boolean;
    class?: string;
  } = $props();

  const user = $derived({
    name:
      personName() ??
      (authStore.userEmail ? undefined : tr("ui.homelabDashboardPage.you")),
    email: authStore.userEmail || "",
  });
  const windowsClient = $derived(
    windowsClientDownload(authStore.deploymentMode, $isSaaSEmbedded),
  );
  const items: AccountMenuItem[] = $derived([
    { label: tr("nav.settings"), href: SETTINGS_HREF, icon: Settings },
    {
      label: tr("nav.edit.title"),
      icon: PanelLeftDashed,
      onSelect: () => (accountNavigation.editing = true),
    },
    // Not an `external` link: the shared pane would cut the name short for its glyph, and a
    // same-tab link would ask a wizard with a draft whether to leave.
    ...(windowsClient
      ? [
          {
            label: tr("clientDownload.windows"),
            icon: Download,
            onSelect: () => startClientDownload(windowsClient),
          },
        ]
      : []),
  ]);

  async function handleSignOut() {
    await authStore.logout({ manualLogin: true });
  }
</script>

{#snippet extra()}<DisplayMenu />{/snippet}

<div data-onboarding-anchor="user-menu" class={className}>
  <AccountMenu
    {user}
    {items}
    {placement}
    variant={compact ? "compact" : "card"}
    openOnHover={placement !== "down"}
    menuLabel={tr("accountMenu.label")}
    onSignOut={handleSignOut}
    signOutLabel={tr("accountMenu.signOut")}
    {extra}
  />
</div>
