<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { page } from "$app/state";
  import { goto } from "$app/navigation";
  import { ArrowLeft, CheckCircle2, KeyRound, Monitor } from "@lucide/svelte";
  import { onMount } from "svelte";
  import { createLocalOwnerAccount } from "#lib/auth/local-owner.js";
  import {
    sanitizeAuthReturnTo,
    withAuthReturnTo,
  } from "#lib/auth/login-experience.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    deriveLocalOwnerName,
    hasWindowsLocalClientContext,
    localSetupReady,
    rememberWindowsLocalClientContext,
    selfHostedOnboardingUrl,
  } from "#lib/client/windows-onboarding.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import HomelabBrandLogo from "#lib/components/HomelabBrandLogo.svelte";
  import Button from "#lib/components/ui/Button.svelte";

  let adminEmail = $state("");
  let adminPassword = $state("");
  let bootstrapPassword = $state("");
  let existingOwnerEmail = $state("");
  let existingOwnerPassword = $state("");
  let loading = $state(true);
  let submitting = $state(false);
  let saved = $state(false);
  let error = $state("");
  let signedInEmail = $state("");
  let setupAvailable = $state(true);

  const canSubmit = $derived(
    setupAvailable &&
      bootstrapPassword.trim().length > 0 &&
      localSetupReady(adminEmail, adminPassword),
  );
  const canSignInExistingOwner = $derived(
    !setupAvailable &&
      existingOwnerEmail.trim().length > 0 &&
      existingOwnerPassword.length > 0,
  );
  const ownerName = $derived(deriveLocalOwnerName(adminEmail));
  const windowsClient = $derived(
    page.url.searchParams.get("client") === "windows",
  );
  const operatorEntryPath = $derived(
    sanitizeAuthReturnTo(page.url.searchParams.get("return_to")),
  );
  const backHref = $derived(
    windowsClient
      ? "/client/onboarding?client=windows"
      : withAuthReturnTo("/login", operatorEntryPath),
  );
  // Homelab on a server runs in the container of the self-run guide.
  const bootstrapCommand =
    "docker compose exec --user 10001:10001 homelab /app/homelab owner bootstrap";
  // The Windows client signs this computer in at every start. Without a local
  // owner there is no password to enter and no command that could issue one:
  // the database and session settings exist only inside the running client.
  const reopenToSignIn = $derived(windowsClient && setupAvailable);

  function openOperatorUi() {
    window.location.replace(operatorEntryPath);
  }

  onMount(async () => {
    if (windowsClient) {
      // The Windows client's first start on this computer asks the first-start question once.
      let firstStart = false;
      try {
        firstStart = !hasWindowsLocalClientContext(window.localStorage);
      } catch {
        // Without storage there is nothing to remember; the client opens as before.
      }
      if (firstStart) {
        await goto(selfHostedOnboardingUrl, { replaceState: true });
        return;
      }
      try {
        rememberWindowsLocalClientContext(window.localStorage);
      } catch {
        // Storage can be unavailable in restricted browser contexts.
      }
    }

    await authStore.init();
    if (authStore.isAuthenticated) {
      signedInEmail = authStore.userEmail || "";
      saved = true;
      openOperatorUi();
      return;
    }
    setupAvailable = authStore.isFirstRun;
    loading = false;
  });

  function enterAsOwner(email: string) {
    signedInEmail = email;
    bootstrapPassword = "";
    saved = true;
    openOperatorUi();
  }

  function showExistingOwnerSignIn(email: string) {
    setupAvailable = false;
    existingOwnerEmail = email;
  }

  async function saveLocalSetup() {
    if (!canSubmit || submitting) return;

    error = "";
    submitting = true;

    try {
      const email = await createLocalOwnerAccount({
        email: adminEmail,
        password: adminPassword,
        passwordConfirm: adminPassword,
        currentPassword: bootstrapPassword,
        isFirstRun: authStore.isFirstRun,
      });
      const ok = await authStore.loginWithPassword(email, adminPassword);
      if (!ok) {
        // The owner exists now, so what is left to do is the sign-in.
        showExistingOwnerSignIn(email);
        error = tr("ui.clientLocal.localOwnerWasCreatedBut");
        return;
      }
      enterAsOwner(email);
    } catch (err) {
      const parsed = parseApiError(err);
      const email = adminEmail.trim();
      // An earlier attempt may have created this owner although its answer
      // never arrived. Refused input (400) or a wrong bootstrap password (401)
      // created nothing.
      if (parsed.status !== 400 && parsed.status !== 401) {
        if (await authStore.loginWithPassword(email, adminPassword)) {
          enterAsOwner(email);
          return;
        }
        if (parsed.status === 403) {
          // Somebody else's setup: the sign-in form says it is configured.
          showExistingOwnerSignIn(email);
          return;
        }
      }
      if (parsed.status === 401) {
        error = tr("ui.clientLocal.bootstrapPasswordWrong");
        return;
      }
      error =
        parsed.fieldErrors.email?.message ||
        parsed.fieldErrors.password?.message ||
        parsed.message ||
        (err instanceof Error
          ? err.message
          : tr("ui.clientLocal.localSetupFailed"));
    } finally {
      submitting = false;
    }
  }

  async function signInExistingOwner() {
    if (!canSignInExistingOwner || submitting) return;

    error = "";
    submitting = true;

    try {
      const ok = await authStore.loginWithPassword(
        existingOwnerEmail,
        existingOwnerPassword,
      );
      if (!ok) {
        error = authStore.error || tr("ui.clientLocal.localSignInFailed");
        return;
      }
      signedInEmail = existingOwnerEmail;
      saved = true;
      openOperatorUi();
    } finally {
      submitting = false;
    }
  }
</script>

<svelte:head>
  <title>Homelab Runtime</title>
</svelte:head>

<main class="min-h-screen bg-background text-foreground">
  <section
    class="mx-auto flex min-h-screen w-full max-w-6xl flex-col px-6 py-8"
  >
    <header class="flex items-center justify-between">
      <a
        href={backHref}
        class="inline-flex items-center gap-2 text-sm font-semibold text-muted-foreground"
      >
        <ArrowLeft class="h-4 w-4" />
        {tr("ui.importExportModal.back")}
      </a>
      <HomelabBrandLogo
        sizes="214px"
        class="h-10 w-auto max-w-[min(58vw,360px)] object-contain object-right"
      />
    </header>
    <div class="grid flex-1 items-center gap-10 py-10 lg:grid-cols-[1fr_0.9fr]">
      <div class="max-w-xl">
        <div
          class="mb-7 inline-flex items-center gap-2 rounded-md border border-border bg-muted/40 px-3 py-2 text-sm font-semibold"
        >
          <Monitor class="h-4 w-4" />
          {windowsClient
            ? tr("ui.clientOnboarding.localWindowsInstallation")
            : tr("ui.clientLocal.selfHostedLocalOwner")}
        </div>
        <h1
          class="text-5xl font-semibold leading-tight tracking-normal text-foreground"
        >
          {tr("ui.clientLocal.localHomelabSetup")}
        </h1>
        {#if !windowsClient}
          <p class="mt-5 text-lg leading-8 text-muted-foreground">
            {tr("ui.clientLocal.createOrSignInAs")}
          </p>
        {/if}
      </div>
      <form
        data-kx="plate"
        class="p-6"
        onsubmit={(event) => {
          event.preventDefault();
          if (setupAvailable) {
            void saveLocalSetup();
            return;
          }
          void signInExistingOwner();
        }}
      >
        {#if loading}
          <div
            class="rounded-md border border-border bg-muted/40 p-4 text-sm text-muted-foreground"
          >
            {tr("ui.clientLocal.checkingLocalAuthState")}
          </div>
        {:else if saved}
          <div
            class="rounded-xl border border-success/30 bg-success/5 p-4 text-sm text-success"
          >
            <div class="flex items-center gap-2 font-semibold">
              <CheckCircle2 class="h-4 w-4" />
              {tr("ui.clientLocal.localOwnerSignedIn")}
            </div>
            {#if signedInEmail}
              <p class="mt-2 text-xs text-success">{signedInEmail}</p>
            {/if}
          </div>
        {:else if reopenToSignIn}
          <p
            class="text-base leading-7 text-foreground"
            data-testid="windows-local-reopen"
          >
            {tr("ui.clientLocal.reopenToSignIn")}
          </p>
        {:else}
          {#if error}
            <div
              role="alert"
              class="mb-5 rounded-xl border border-destructive/30 bg-destructive/5 p-4 text-sm text-destructive"
            >
              {error}
            </div>
          {/if}
          {#if !setupAvailable}
            <div
              class="mb-5 flex items-center gap-2 text-lg font-semibold text-foreground"
            >
              <KeyRound class="h-5 w-5 text-primary" />
              {tr("ui.clientLocal.localOwnerSignIn")}
            </div>
            <p class="mb-5 text-sm leading-6 text-muted-foreground">
              {tr("ui.clientLocal.thisDeviceIsAlreadyConfigured")}
            </p>
            <label
              class="block text-sm font-semibold text-foreground"
              for="existing-owner-email">{tr("ui.clientLocal.email")}</label
            >
            <input
              id="existing-owner-email"
              data-testid="windows-local-existing-email"
              class="mt-2 h-10 w-full rounded-md border border-border bg-background px-3 text-sm outline-none focus:border-primary"
              bind:value={existingOwnerEmail}
              type="email"
              autocomplete="email"
              placeholder="you@example.com"
              required
              disabled={submitting}
            />
            <label
              class="mt-5 block text-sm font-semibold text-foreground"
              for="existing-owner-password"
              >{tr("ui.clientLocal.password")}</label
            >
            <input
              id="existing-owner-password"
              data-testid="windows-local-existing-password"
              class="mt-2 h-10 w-full rounded-md border border-border bg-background px-3 text-sm outline-none focus:border-primary"
              bind:value={existingOwnerPassword}
              type="password"
              autocomplete="current-password"
              minlength="8"
              required
              disabled={submitting}
            />
            <Button
              type="submit"
              variant="primary"
              testId="windows-local-existing-submit"
              disabled={!canSignInExistingOwner || submitting}
              class="mt-6 w-full"
            >
              {submitting
                ? tr("ui.clientLocal.signingIn")
                : tr("ui.clientLocal.signInLocally")}
            </Button>
          {:else}
            <div
              class="mb-5 flex items-center gap-2 text-lg font-semibold text-foreground"
            >
              <KeyRound class="h-5 w-5 text-primary" />
              {tr("ui.clientLocal.firstLocalAdmin")}
            </div>
            <p class="mb-5 text-sm leading-6 text-muted-foreground">
              {tr("ui.clientLocal.bootstrapGuidance", {
                command: bootstrapCommand,
              })}
            </p>
            <label
              class="block text-sm font-semibold text-foreground"
              for="bootstrap-password"
            >
              {tr("ui.clientLocal.bootstrapPassword")}
            </label>
            <input
              id="bootstrap-password"
              class="mb-5 mt-2 h-10 w-full rounded-md border border-border bg-background px-3 text-sm outline-none focus:border-primary"
              bind:value={bootstrapPassword}
              type="password"
              autocomplete="off"
              required
              disabled={submitting}
            />
            <label
              class="block text-sm font-semibold text-foreground"
              for="admin-email">{tr("ui.clientLocal.email")}</label
            >
            <input
              id="admin-email"
              data-testid="windows-local-admin-email"
              class="mt-2 h-10 w-full rounded-md border border-border bg-background px-3 text-sm outline-none focus:border-primary"
              bind:value={adminEmail}
              type="email"
              autocomplete="email"
              placeholder="you@example.com"
              required
              disabled={submitting}
            />
            {#if ownerName}
              <p class="mt-2 text-xs text-muted-foreground">
                {tr("ui.clientLocal.ownerName", { name: ownerName })}
              </p>
            {/if}
            <label
              class="mt-5 block text-sm font-semibold text-foreground"
              for="admin-password">{tr("ui.clientLocal.password")}</label
            >
            <input
              id="admin-password"
              data-testid="windows-local-admin-password"
              class="mt-2 h-10 w-full rounded-md border border-border bg-background px-3 text-sm outline-none focus:border-primary"
              bind:value={adminPassword}
              type="password"
              autocomplete="new-password"
              minlength="8"
              required
              disabled={submitting}
            />
            <Button
              type="submit"
              variant="primary"
              testId="windows-local-setup-submit"
              disabled={!canSubmit || submitting}
              class="mt-6 w-full"
            >
              {submitting
                ? tr("ui.clientLocal.creatingLocalOwner")
                : tr("ui.clientLocal.continueLocalSetup")}
            </Button>
          {/if}
        {/if}
      </form>
    </div>
  </section>
</main>
