<script lang="ts">
  /**
   * The Companion, mounted once for the whole app.
   *
   * There is no Homelab panel to build. AI Platform serves the only panel
   * renderer and hosts mount it through `mountCompanion()`
   * (internal/plans/AI-FLOATING-PANEL-V2-PLAN.md, decision 1) — so this component is a mount
   * point and a settings bridge, not a chat UI. It is deliberately small: every
   * line of local chrome here is a line that drifts from the other hosts.
   *
   * `launcher: "builtin"` is the whole point. The SDK's own launcher renders
   * the real Kubi (the Workbench-ported mascot, `createKubi`) with its idle /
   * thinking / listening states and the account's avatar and position
   * preferences. A host-owned launcher — what the Workbench still has — means a
   * third mascot to keep in step. Homelab takes the shared one.
   *
   * Transport is `token`, the same as the Workbench: the panel asks for the
   * user's own Auth0 access token for the Gateway audience. A same-origin
   * relay signed with Homelab's service secret was the first attempt and it
   * cannot work — the Gateway edge accepts service auth in place of a user JWT
   * on four paths only, none of them the Companion's, because `/v1/ai/*`
   * entitles against the real user. Probing production returned 401 on every
   * Companion route.
   */
  import { onMount, untrack } from "svelte";
  import {
    mountCompanion,
    type CompanionController,
    type CompanionLayout,
  } from "@kombiverselabs/embed";
  import { TRANSIENT_PANEL_DISMISS_EVENT } from "@kombiverselabs/ui/shell";
  import {
    companionMountOptions,
    companionPageContext,
    resolveCompanionAppearance,
    resolveCompanionFinish,
  } from "#lib/companion/options.js";
  import { pageLabel } from "#lib/companion/page-label.js";
  import { companionStackIdentityFromAccount } from "#lib/companion/stack-identity.js";
  import {
    registerCompanion,
    reportCompanionOpen,
  } from "#lib/companion/ask.svelte.js";
  import { getGatewayToken } from "#lib/auth/gateway-auth.js";
  import {
    stackIdentity,
    type StackIdentity,
  } from "#lib/stores/stackIdentity.js";
  import { accountNavigation } from "#lib/stores/accountNavigation.svelte.js";
  import { theme } from "#lib/stores/theme.js";
  import {
    currentAiSetup,
    refreshAiSetup,
    subscribeAiSetup,
  } from "#lib/ai/ai-setup-state.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { get } from "svelte/store";
  import {
    currentViewContext,
    subscribeViewContext,
  } from "#lib/stores/viewContext.svelte.js";

  let {
    enabled = true,
    onOpenChange,
    onLayoutChange,
  }: {
    /**
     * The person's switch for this panel (the Companion control). Off, the SDK's
     * launcher and frame stay mounted inside the hidden, inert anchor below, so the
     * conversation and an unsent draft are there when it comes back; the panel is
     * minimised, takes no question from a screen and claims no room beside the page.
     */
    enabled?: boolean;
    onOpenChange?: (open: boolean) => void;
    onLayoutChange?: (layout: Exclude<CompanionLayout, "inline">) => void;
  } = $props();

  let mount = $state<HTMLDivElement | null>(null);
  let controller = $state.raw<CompanionController | null>(null);
  // The last open state the SDK reported, for the Companion control.
  let lastOpen = false;

  // Screens and the Companion control reach the panel only while it is switched on.
  $effect(() => {
    const current = controller;
    if (!current || !enabled) return;
    return untrack(() => {
      const unregister = registerCompanion(current);
      reportCompanionOpen(current, lastOpen);
      return unregister;
    });
  });
  $effect(() => {
    const current = controller;
    if (current && !enabled) untrack(() => current.close());
  });

  /* Read the appearance the theme store already resolved onto the document
   * rather than resolving it a second time: two resolutions can disagree, and
   * then the app and the panel show different themes on one screen. */
  const currentAppearance = () =>
    resolveCompanionAppearance(document.documentElement.dataset.theme);
  const currentFinish = () =>
    resolveCompanionFinish(document.documentElement.dataset.finish);

  onMount(() => {
    if (!mount) return;

    const pageContext = (view = currentViewContext()) =>
      companionPageContext(
        view,
        document.documentElement.lang || "en",
        currentAiSetup(),
      );
    // Initial context covers a synchronous open notification during mount.
    let syncContext = (_view = currentViewContext()) => {};

    let running = false;
    const mounted: CompanionController = mountCompanion(mount, {
      ...companionMountOptions({
        getToken: getGatewayToken,
        appearance: currentAppearance(),
        finish: currentFinish(),
        locale: document.documentElement.lang || "en",
        messages: {
          frameTitle: tr("companion.frameTitle"),
          openLauncher: tr("companion.open"),
          closeLauncher: tr("companion.close"),
          startVoiceAgent: tr("companion.startVoiceAgent"),
          launcherLabel: tr("companion.launcherLabel"),
        },
        stackIdentity: companionStackIdentityFromAccount(get(stackIdentity)),
      }),
      initialContext: pageContext(),
      onOpenChange: (open) => {
        if (open) {
          // Switched off, the panel stays minimised whatever asks it to open.
          if (!enabled) {
            queueMicrotask(() => mounted.close());
            return;
          }
          syncContext();
          // The AI setup may have changed since the last read; the panel gets it before the next turn.
          void refreshAiSetup();
        }
        // Reported to the Companion control once registered (`reportCompanionOpen` ignores
        // a controller that is not); a notification during mount is kept for then.
        lastOpen = open;
        if (controller) reportCompanionOpen(controller, open);
        onOpenChange?.(open);
      },
      onLayoutChange: (layout) => onLayoutChange?.(layout),
      // The Companion may have arranged the navigation: read it once a run ends.
      onRunState: ({ pending, phase }) => {
        const active = pending || phase === "thinking" || phase === "working";
        if (running && !active) void accountNavigation.refresh();
        running = active;
      },
    });
    syncContext = (view = currentViewContext()) => {
      const context = pageContext(view);
      mounted.setContext(
        context,
        (view && pageLabel(view.route)) ?? context.page?.title,
      );
    };
    const unsubscribeContext = subscribeViewContext(syncContext);
    const unsubscribeAiSetup = subscribeAiSetup(() => syncContext());

    const syncStackIdentity = (identity: StackIdentity | null) => {
      const launcherIdentity = companionStackIdentityFromAccount(identity);
      if (
        "setStackIdentity" in mounted &&
        typeof mounted.setStackIdentity === "function"
      ) {
        mounted.setStackIdentity(launcherIdentity);
      }
    };

    /* Through the controller, never by remounting: an axis change must repaint
     * the panel without replacing the iframe, because replacing it would
     * discard the conversation in progress. */
    const unsubscribeTheme = theme.subscribe(() => {
      mounted.setTheme(currentAppearance());
    });
    const unsubscribeFinish = theme.finish.subscribe(() => {
      mounted.setDesign({ finish: currentFinish() });
    });
    const unsubscribeIdentity = stackIdentity.subscribe(syncStackIdentity);
    // Registered with screens by the effect above while the switch is on.
    controller = mounted;

    /* The app's own "close transient panels" signal — the same one the nav
     * flyouts and the notification bell answer. A floating Companion is a
     * transient panel like any other. */
    const closeOnDismiss = () => mounted.close();
    window.addEventListener(TRANSIENT_PANEL_DISMISS_EVENT, closeOnDismiss);

    return () => {
      unsubscribeTheme();
      unsubscribeFinish();
      unsubscribeIdentity();
      unsubscribeContext();
      unsubscribeAiSetup();
      controller = null;
      window.removeEventListener(TRANSIENT_PANEL_DISMISS_EVENT, closeOnDismiss);
      mounted.destroy();
    };
  });
</script>

<!--
  A zero-size fixed anchor. The SDK positions its own launcher and frame; this
  host only gives it a stable place in the document and stays out of the way.
  Nothing here reaches into the panel's internals — CMO and the Workbench both
  restyle the SDK's own nodes with `!important`, which is what makes their
  companion chrome unshareable.
-->
<div
  bind:this={mount}
  class="companion-mount"
  data-testid="companion-mount"
  hidden={!enabled}
  inert={!enabled}
></div>

<style>
  .companion-mount {
    position: fixed;
    inset: auto 0 0 auto;
    width: 0;
    height: 0;
    overflow: visible;
    z-index: 60;
  }

  /* Switched off: the SDK's launcher and frame live inside this anchor, so they
   * are hidden with it while the frame keeps its document. */
  .companion-mount[hidden] {
    display: none;
  }

  /*
   * Give the docked panel real room instead of letting it cover the page.
   *
   * The anchor above is deliberately zero-size and the SDK's sidepanel root is
   * `position: fixed`, so nothing in this app's layout knew the panel existed
   * and it simply lay over the content. The SDK states how much horizontal
   * room it is taking (`--kombify-companion-dock-inline-size`: 0px floating,
   * the rail's width collapsed, the frame width open including expanded), so
   * one declaration is correct in every state and no host-side conditions are
   * needed. Kept here rather than in +layout.svelte because it belongs to the
   * Companion integration, and because the shell renders `<main>` in more than
   * one branch. The fallback keeps this inert on SDK versions that predate the
   * property.
   */
  :global(main) {
    padding-inline-end: var(--kombify-companion-dock-inline-size, 0px);
    transition: padding-inline-end 180ms ease;
  }

  /* A switched-off panel claims no room, even a docked rail the SDK still counts. */
  :global(:root:has(.companion-mount[hidden]) main) {
    padding-inline-end: 0px;
  }

  /*
   * Keep the page clear of the floating launcher (Kubi). The SDK places it 16px
   * from the bottom corner at its launcher size (`@kombiverselabs/embed/
   * launcher-metrics`: small 72, medium 92, large 120 px), outside this app's
   * layout, so it lay over the last dashboard row and the footer links. The
   * shell reads the reserve: the content keeps it free at its end and the
   * footer on the launcher's side. Docked, in the rail or switched off, the
   * launcher reserves nothing.
   */
  :global(:root:has(.companion-mount:not([hidden]) [data-kombify-companion][data-layout="floating"])) {
    --homelab-launcher-reserve: 108px;
  }
  :global(:root:has(.companion-mount:not([hidden]) [data-kombify-companion][data-layout="floating"][data-launcher-size="small"])) {
    --homelab-launcher-reserve: 88px;
  }
  :global(:root:has(.companion-mount:not([hidden]) [data-kombify-companion][data-layout="floating"][data-launcher-size="large"])) {
    --homelab-launcher-reserve: 136px;
  }
  :global(:root:has(.companion-mount:not([hidden]) [data-kombify-companion][data-layout="floating"][data-position="bottom-left"])) {
    --homelab-launcher-left: 1;
  }

  @media (prefers-reduced-motion: reduce) {
    :global(main) {
      transition: none;
    }
  }
</style>
