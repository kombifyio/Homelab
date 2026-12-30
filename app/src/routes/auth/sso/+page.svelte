<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  /**
   * SSO Landing Page
   *
   * This page handles SSO redirects from kombify Cloud Portal.
   * Embedded portal users request a short-lived SSO JWT from the parent frame.
   * Legacy top-level redirects may still provide a token in the URL fragment.
   *
   * Flow:
   * 1. Portal loads: /auth/sso?embedded=true&return_url=/dashboard
   * 2. This page requests the token via postMessage, or reads legacy fragments
   * 3. Sends token to /api/v1/auth/portal-verify
   * 4. On success, the backend establishes homelab_session and this page
   *    redirects to return_url
   */

  import { onMount } from "svelte";
  import { goto } from "$app/navigation";
  import { browser } from "$app/env";
  import { refreshEmbeddedCloudSession } from "#lib/auth/embedded-session.js";
  import {
    buildSsoContinuationPath,
    resolveSsoReturnTo,
    withAuthReturnTo,
  } from "#lib/auth/login-experience.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { deploymentMode } from "#lib/stores/deploymentMode.js";
  import {
    hostNavigationRequested,
    withHostNavigation,
  } from "#lib/embedded-navigation.js";
  import { Loader2, CheckCircle, XCircle } from "@lucide/svelte";

  // State
  let status = $state<"loading" | "success" | "error">("loading");
  let errorMessage = $state<string | null>(null);
  let returnUrl = $state("/dashboard");
  let isEmbedded = $state(false);
  let hostNavigation = $state(false);
  let mounted = false;

  onMount(() => {
    if (!browser) return;
    mounted = true;

    // Detect embedded mode
    const queryParams = new URLSearchParams(window.location.search);
    isEmbedded =
      queryParams.get("embedded") === "true" || window.self !== window.top;
    hostNavigation = isEmbedded && hostNavigationRequested(queryParams);

    void authenticate();

    return () => {
      mounted = false;
    };
  });

  function replaceContinuationUrl(exchanging = false): void {
    const path = buildSsoContinuationPath({
      returnTo: returnUrl,
      embedded: isEmbedded,
      hostNavigation,
    });
    // Preserve no credential. Reloading before the verified cookie has been
    // adopted must not quietly resume the previous person's valid cookie.
    window.history.replaceState(
      window.history.state,
      "",
      exchanging ? path + "&exchange=pending" : path,
    );
  }

  async function authenticate(fresh = false): Promise<void> {
    status = "loading";
    errorMessage = null;
    const queryParams = new URLSearchParams(window.location.search);

    try {
      // Extract token from URL fragment or query
      const hash = window.location.hash.substring(1);
      const params = new URLSearchParams(hash);
      const credentials = [
        ...params.getAll("token"),
        ...queryParams.getAll("token"),
      ];
      const token =
        credentials.length === 1 ? credentials[0]?.trim() : undefined;
      returnUrl = resolveSsoReturnTo(
        window.location.search,
        window.location.hash,
      );
      const exchanging =
        !isEmbedded && (credentials.length > 0 || queryParams.has("exchange"));
      replaceContinuationUrl(exchanging);
      if (exchanging && !token)
        throw new Error(tr("ui.auth.portalSignInDidNot"));
      if (isEmbedded) {
        const refreshed = await refreshEmbeddedCloudSession({ fresh });
        if (!refreshed) {
          throw new Error(tr("ui.authSso.yourKombifyCloudSessionCould"));
        }
        await deploymentMode.init(authStore.deploymentMode);
        await finishAuthentication();
        return;
      }

      if (token) {
        await completeLegacyLogin(token);
        return;
      }

      // A reload during the post-exchange handoff arrives here after
      // replaceState stripped the one-time token. Confirm whether the browser
      // already holds a verified session before failing.
      await authStore.refreshSession({ embedded: false });
      await deploymentMode.init(authStore.deploymentMode);
      if (authStore.gatewayLoginRedirecting) return;
      if (authStore.isAuthenticated) {
        await finishAuthentication();
        return;
      }

      throw new Error(tr("ui.authSso.noSsoTokenProvided"));
    } catch (err) {
      if (!mounted) return;
      status = "error";
      errorMessage =
        err instanceof Error
          ? err.message
          : tr("ui.authSso.ssoAuthenticationFailed");
    }
  }

  async function completeLegacyLogin(token: string): Promise<void> {
    await authStore.completePortalLogin(token);
    if (!mounted) return;
    replaceContinuationUrl();
    await authStore.init({ embedded: false });
    await deploymentMode.init(authStore.deploymentMode);
    if (authStore.gatewayLoginRedirecting) return;
    if (!authStore.isAuthenticated) {
      throw new Error(tr("ui.auth.portalSignInDidNot"));
    }
    await finishAuthentication();
  }

  async function finishAuthentication(): Promise<void> {
    if (!mounted) return;
    status = "success";
    // SvelteKit 3: goto() rejects destinations that do not resolve to an
    // application route, so a caller-supplied return_url can no longer strand
    // the user on this page. Fall back to the default landing route.
    try {
      await goto(hostNavigation ? withHostNavigation(returnUrl) : returnUrl, {
        replaceState: true,
      });
    } catch {
      await goto(
        hostNavigation ? withHostNavigation("/dashboard") : "/dashboard",
        { replaceState: true },
      );
    }
  }

  function handleRetry(): void {
    if (isEmbedded) {
      void authenticate(true);
      return;
    }
    window.location.href = withAuthReturnTo("/login", returnUrl);
  }
</script>

<svelte:head>
  <title>{tr("ui.authSso.ssoAuthenticationKombifyHomelab")}</title>
</svelte:head>

<div class="min-h-screen bg-background flex items-center justify-center">
  <div class="max-w-md w-full px-6">
    {#if status === "loading"}
      <!-- Loading State -->
      <div class="text-center">
        <div class="mb-6">
          <Loader2 class="h-12 w-12 mx-auto text-primary animate-spin" />
        </div>
        <h1 class="text-2xl font-bold text-foreground mb-2">
          {tr("ui.sso.signingIn")}
        </h1>
        <p class="text-muted-foreground">{tr("ui.sso.verifying")}</p>
      </div>
    {:else if status === "success"}
      <!-- Success State -->
      <div class="text-center">
        <div class="mb-6">
          <CheckCircle class="h-12 w-12 mx-auto text-success" />
        </div>
        <h1 class="text-2xl font-bold text-foreground mb-2">
          {tr("ui.sso.welcomeBack")}
        </h1>
        <p class="text-muted-foreground">{tr("ui.sso.redirecting")}</p>
      </div>
    {:else}
      <!-- Error State -->
      <div class="text-center">
        <div class="mb-6">
          <XCircle class="h-12 w-12 mx-auto text-destructive" />
        </div>
        <h1 class="text-2xl font-bold text-foreground mb-2">
          {tr("ui.sso.failed")}
        </h1>
        <p class="text-muted-foreground mb-6">
          {errorMessage || tr("ui.authSso.unableToVerifyYourCredentials")}
        </p>
        <div class="space-y-3">
          <button
            onclick={handleRetry}
            data-kx="control"
            data-variant="primary"
            class="w-full py-3 px-4 rounded-lg font-medium"
          >
            {tr("ui.sso.tryAgain")}
          </button>
          {#if !isEmbedded}
            <a
              href="/"
              class="block w-full py-3 px-4 bg-secondary hover:bg-secondary/80 text-foreground rounded-lg font-medium transition-colors text-center"
            >
              {tr("ui.sso.goHome")}
            </a>
          {/if}
        </div>
      </div>
    {/if}
  </div>
</div>
