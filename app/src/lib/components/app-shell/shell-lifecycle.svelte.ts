import { companion } from "#lib/creation/companion.js";
import { browser } from "$app/env";
import { afterNavigate } from "$app/navigation";
import { page } from "$app/state";
import { onMount } from "svelte";
import { get } from "svelte/store";
import { TRANSIENT_PANEL_DISMISS_EVENT } from "@kombiverselabs/ui/shell";
import { refreshAiSetup, startAiSetup } from "#lib/ai/ai-setup-state.js";
import { isAuthSsoPath } from "#lib/auth/login-experience.js";
import { getInfo } from "#lib/api/health.js";
import {
  sessionNavigationChanged,
  watchSessionDrafts,
} from "#lib/auth/session-navigation.js";
import {
  SESSION_RENEWAL_ROUTE,
  sessionRenewal,
} from "#lib/auth/session-renewal.svelte.js";
import { STEP_UP_COMPLETE_PATH } from "#lib/auth/step-up.js";
import { appDeployLabel, productIdentityLabel } from "#lib/config.js";
import { withHostNavigation } from "#lib/embedded-navigation.js";
import { initI18n } from "#lib/i18n.svelte.js";
import { onboardingStore } from "#lib/onboarding/store.svelte.js";
import {
  accountNavigation,
  navigationOwner,
} from "#lib/stores/accountNavigation.svelte.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  deploymentMode,
  isHostNavigationOwned,
} from "#lib/stores/deploymentMode.js";
import { features, loadFeatures } from "#lib/stores/features.js";
import { navPreview } from "#lib/stores/navPreview.svelte.js";
import { destroyBridge, initBridge } from "#lib/stores/postMessageBridge.js";
import {
  clearStackIdentity,
  hydrateStackIdentityFromBackend,
  initStackIdentity,
} from "#lib/stores/stackIdentity.js";
import { theme } from "#lib/stores/theme.js";
import {
  initViewContext,
  setViewContextRoute,
} from "#lib/stores/viewContext.svelte.js";

const MOBILE_BREAKPOINT = 768;
const COMPACT_RAIL_BREAKPOINT = 1024;

export interface ShellLifecycleOptions {
  onDesktopViewport: () => void;
}

export function createShellLifecycle(options: ShellLifecycleOptions) {
  let productIdentity = $state("");
  let viewportWidth = $state(
    browser ? window.innerWidth : COMPACT_RAIL_BREAKPOINT,
  );
  const isMobileViewport = $derived(viewportWidth < MOBILE_BREAKPOINT);
  const isCompactViewport = $derived(
    viewportWidth >= MOBILE_BREAKPOINT &&
      viewportWidth < COMPACT_RAIL_BREAKPOINT,
  );
  const framed = browser && window.parent !== window;

  // A page that needs a signed-in person has settled the sign-in before this
  // layout exists. It then starts in its final shell: a page built in the
  // signed-out branch first would be thrown away and load everything twice.
  // A framed page may still wait for the session of its host.
  const signInSettled =
    browser && authStore.ready && (!framed || authStore.isAuthenticated);
  if (signInSettled) {
    initStackIdentity();
    // Nothing is awaited inside when the mode is given: the shell is chosen
    // before the first render.
    void deploymentMode.init(authStore.deploymentMode).catch(() => {});
  }
  let authInitialized = $state(signInSettled);
  let authSyncVersion = 0;
  const onSso = $derived(isAuthSsoPath(page.url.pathname));

  // The callback owns sign-in, including a possible Gateway redirect. Do
  // not race it with a read of the cookie left by the preceding account.
  $effect(() => {
    if (!authInitialized && !onSso && authStore.ready) authInitialized = true;
  });

  async function loadApiInfo() {
    try {
      const info = await getInfo();
      productIdentity = productIdentityLabel(info.version, info.revision);
    } catch (err) {
      console.error("Failed to fetch API info", err);
      productIdentity = appDeployLabel;
    }
  }

  async function refreshEmbeddedSessionIfNeeded() {
    if (typeof window === "undefined") return;
    if (window.parent === window) return;
    if (authStore.deploymentMode !== "saas") return;

    const { refreshEmbeddedCloudSession } =
      await import("#lib/auth/embedded-session.js");
    await refreshEmbeddedCloudSession();
  }

  // The account's AI use needs the signed-in session: read it again at every sign-in and sign-out.
  $effect(() => {
    if (companion || !authInitialized || onSso) return;
    void authStore.isAuthenticated;
    void refreshAiSetup(true);
  });

  $effect(() => {
    if (companion || !authInitialized || onSso) {
      return;
    }

    const authenticated = authStore.isAuthenticated;
    const sessionKind = authStore.v2SessionActive ? "v2" : "local";
    const userEmail = authStore.userEmail;
    const currentVersion = ++authSyncVersion;

    if (!authenticated) {
      features.reset();
      clearStackIdentity();
      navPreview.clear();
      onboardingStore.clear();
      // A check without an answer is no sign-out: the shell keeps its rail.
      if (!authStore.v2SessionUnconfirmed) accountNavigation.close();
      return;
    }
    void accountNavigation.open(navigationOwner());
    // Flyout contents: loaded once per identity, never on hover.
    navPreview.load(userEmail || "anonymous");
    void onboardingStore.load(userEmail || "anonymous");

    void (async () => {
      try {
        await refreshEmbeddedSessionIfNeeded();
        await Promise.all([
          loadFeatures(true),
          hydrateStackIdentityFromBackend(),
        ]);
      } finally {
        const staleSync = currentVersion !== authSyncVersion;
        const sessionChanged =
          !authStore.isAuthenticated ||
          authStore.userEmail !== userEmail ||
          (authStore.v2SessionActive ? "v2" : "local") !== sessionKind;

        if (!staleSync && sessionChanged) {
          features.reset();
          clearStackIdentity();
        }
      }
    })();
  });

  // Any transient panel (nav flyout, user menu) closes on navigation; the
  // package listens for this event and the product decides when to fire it.
  afterNavigate(() => {
    if (sessionNavigationChanged()) void sessionRenewal.onNavigation();
    window.dispatchEvent(new CustomEvent(TRANSIENT_PANEL_DISMISS_EVENT));

    // Cloud-owned embeds may navigate through content links or a parent
    // postMessage without repeating the ownership flag. Keep it in the URL so
    // a subsequent reload cannot unexpectedly restore the tool's own chrome.
    if (get(isHostNavigationOwned)) {
      const currentPath = `${window.location.pathname}${window.location.search}${window.location.hash}`;
      const preservedPath = withHostNavigation(currentPath);
      if (preservedPath !== currentPath) {
        window.history.replaceState(window.history.state, "", preservedPath);
      }
    }
  });

  // Name the page for the host (inside kombify Cloud its Companion cannot see
  // this frame). Pages add the object they show on top of this.
  $effect(() => {
    setViewContextRoute(page.url.pathname);
  });

  // Initialize i18n and deployment mode on mount
  onMount(() => {
    const stopSessionDrafts = watchSessionDrafts();
    document.getElementById("homelab-initial-loading")?.remove();
    if (companion) {
      // Only the sheet lives here. No account menus, navigation previews or second Companion.
      theme.init();
      initI18n();
      void authStore.init().then(() => deploymentMode.init(authStore.deploymentMode));
      return stopSessionDrafts;
    }
    // Initialize bridge early when in iframe to receive theme messages ASAP
    if (window.parent !== window) {
      initBridge();
    }
    const stopViewContext = initViewContext();
    const stopNavigation = accountNavigation.watch();
    // Which AI the person has set rides on every panel turn and error report (support context).
    const stopAiSetup = startAiSetup();

    if (!signInSettled) initStackIdentity();
    theme.init();
    initI18n();
    void loadApiInfo();
    if (!signInSettled) {
      void (async () => {
        try {
          // The step-up completion page only reports to the frame that opened
          // its window and closes, and the session renewal route only hands
          // its window to Universal Login. Neither may start a sign-in of its
          // own: a standalone SaaS load would, and could navigate the window
          // away before it finishes.
          if (
            !onSso &&
            page.url.pathname !== STEP_UP_COMPLETE_PATH &&
            page.url.pathname !== SESSION_RENEWAL_ROUTE
          ) {
            await authStore.init({ embedded: window.parent !== window });
            await deploymentMode.init(authStore.deploymentMode);
            await refreshEmbeddedSessionIfNeeded();
          }
        } finally {
          if (!onSso) authInitialized = true;
        }
      })();
    }

    const syncViewport = () => {
      viewportWidth = window.innerWidth;
      if (viewportWidth >= MOBILE_BREAKPOINT) options.onDesktopViewport();
    };
    syncViewport();

    window.addEventListener("resize", syncViewport);
    return () => {
      stopSessionDrafts();
      stopViewContext();
      stopNavigation();
      stopAiSetup();
      destroyBridge();
      window.removeEventListener("resize", syncViewport);
      authInitialized = false;
    };
  });

  // Use derived stores for reactive values in Svelte 5
  // A session check that got no definite answer is not a signed-out person:
  // the shell stays and the page shows its own error state. The check is
  // repeated once when the page is looked at again (it becomes visible or the
  // window regains focus) or on the next reload (AUTHENTICATION.md §6).
  const isLoggedIn = $derived(
    authStore.isAuthenticated || authStore.v2SessionUnconfirmed,
  );
  // Keep the callback mounted while it finishes signing in. Switching
  // layouts here would consume the same one-time response twice.
  const isAuthPage = $derived(
    onSso ||
      ["/login", SESSION_RENEWAL_ROUTE, STEP_UP_COMPLETE_PATH].includes(
        page.url.pathname,
      ),
  );
  const footerInFlow = $derived(
    page.url.pathname === "/settings" ||
      page.url.pathname.startsWith("/settings/") ||
      page.url.pathname === "/credits",
  );
  const isDashboard = $derived(
    page.url.pathname === "/dashboard" || page.url.pathname === "/dashboard/",
  );

  return {
    framed,
    get productIdentity() {
      return productIdentity;
    },
    get authInitialized() {
      return authInitialized;
    },
    get isMobileViewport() {
      return isMobileViewport;
    },
    get isCompactViewport() {
      return isCompactViewport;
    },
    get isLoggedIn() {
      return isLoggedIn;
    },
    get isAuthPage() {
      return isAuthPage;
    },
    get footerInFlow() {
      return footerInFlow;
    },
    get isDashboard() {
      return isDashboard;
    },
  };
}
