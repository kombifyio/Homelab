<script lang="ts">
  /**
   * The account pane, as Cloud's: the person, Settings, the display row and
   * Sign out. Everything else lives in Settings.
   */
  import { AccountMenu, type AccountMenuItem } from "@kombiverselabs/ui/shell";
  import { Settings } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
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
  const items: AccountMenuItem[] = $derived([
    { label: tr("nav.settings"), href: SETTINGS_HREF, icon: Settings },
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
