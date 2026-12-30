<script lang="ts">
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import {
    hasCompanionBridge,
    probeCompanion,
  } from "#lib/client/companion-bridge.js";
  import { hasLocalAiBridge } from "#lib/client/local-ai-bridge.js";
  import { cloudVaultHref } from "#lib/cloud-links.js";
  import { NotificationPreferences } from "#lib/components/open-core/index.js";
  import McpAgentsSection from "#lib/components/settings/McpAgentsSection.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import { loadDataProfile } from "#lib/data-profile/data-profile.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import { requestIntroductionStart } from "#lib/onboarding/introduction.js";
  import {
    resolveSettingsTab,
    settingsTabHref,
    type SettingsTabSlug,
  } from "#lib/settings/tabs.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { features } from "#lib/stores/features.js";
  import {
    hydrateStackIdentityFromBackend,
    saveStackIdentityToBackend,
    type StackIdentity,
  } from "#lib/stores/stackIdentity.js";
  import { theme } from "#lib/stores/theme.js";
  import { toast } from "#lib/stores/toast.js";
  import {
    SettingsSection,
    SettingsShell,
    type SettingsCategory,
    type SettingsTab,
  } from "@kombiverselabs/ui/settings";
  import { onDestroy, onMount } from "svelte";
  import { createDeploymentsController } from "./parts/deployments-controller.svelte.js";
  import SettingsAccountTab from "./parts/SettingsAccountTab.svelte";
  import SettingsDeleteDeploymentModal from "./parts/SettingsDeleteDeploymentModal.svelte";
  import SettingsDesignTab from "./parts/SettingsDesignTab.svelte";
  import SettingsDestinationRow from "./parts/SettingsDestinationRow.svelte";
  import SettingsHomelabTab from "./parts/SettingsHomelabTab.svelte";
  import SettingsIdentityTab from "./parts/SettingsIdentityTab.svelte";

  // Secondary tabs and the two dialogs are chunks of their own, fetched when
  // first shown (LazyView), so the Account tab every visit opens on does not
  // carry the wizard, the stack transfer or the AI-provider code.
  const loadCompanionSettings = () =>
    import("#lib/components/settings/CompanionSettingsPanel.svelte");
  const loadAiProviderSettings = () =>
    import("#lib/components/settings/AiProviderSettingsPanel.svelte");
  const loadHomelabSettings = () =>
    import("#lib/components/settings/HomelabSettingsPanel.svelte");
  const loadLocalSecrets = () =>
    import("#lib/components/wallet/LocalSecretsPanel.svelte");
  const loadSetupReplayDialog = () =>
    import("#lib/components/onboarding/SetupReplayDialog.svelte");
  const loadStackTransferModal = () =>
    import("#lib/components/StackImportExportModal.svelte");

  // The Companion tab exists only in the Windows client while it can show the desktop Companion:
  // its native side answers the Companion bridge. A browser and the hosted web app never get it.
  // "idle": not asked yet, or an aborted probe that has to be asked again.
  let companionProbe = $state<"no" | "idle" | "probing" | "yes">("no");
  const companionRequested = $derived(
    page.url.searchParams.get("tab")?.trim().toLowerCase() === "companion",
  );
  const companionTab = $derived(
    companionProbe === "yes" ||
      ((companionProbe === "probing" || companionProbe === "idle") &&
        companionRequested),
  );
  // AI providers: the Windows client only (its shell holds the shared local AI runtimes), behind
  // the flag `local_ai_providers` (off by default).
  const allFeatures = features.allFeatures;
  const aiProvidersTab = $derived(
    hasLocalAiBridge() &&
      ($allFeatures.get("local_ai_providers")?.enabled ?? false),
  );
  // Where credentials live is the deployment's: the kombify Vault in Cloud
  // when it is hosted, else this install's own local secrets.
  const hostedVault = $derived(authStore.walletSource === "kombify");
  const activeTab = $derived(
    resolveSettingsTab(
      page.url.searchParams.get("tab"),
      companionTab,
      aiProvidersTab,
      hostedVault,
    ),
  );
  // `?tab=vault` on a self-hosted install, or `?tab=secrets` on a hosted one,
  // names the other store: the address becomes the one of the page it opened.
  $effect(() => {
    const requested = page.url.searchParams.get("tab")?.trim().toLowerCase();
    if (
      authStore.modeDetected &&
      (requested === "vault" || requested === "secrets") &&
      requested !== activeTab
    ) {
      void goto(`${settingsTabHref(activeTab)}${page.url.hash}`, {
        replace: true,
      });
    }
  });
  // Cloud's three headings in the subpanel (KOMBIFY-DESIGN-SYSTEM-STANDARD §10.2.3): the
  // person, their homelab, and what connects to it.
  const settingsCategories: readonly SettingsCategory[] = $derived([
    { id: "account", label: tr("ui.settings.categoryAccount") },
    { id: "homelab", label: tr("ui.settings.categoryHomelab") },
    { id: "connections", label: tr("ui.settings.categoryConnections") },
  ]);
  const settingsTabs: readonly SettingsTab[] = $derived([
    { slug: "account", label: tr("ui.settings.profile"), category: "account" },
    {
      slug: "notifications",
      label: tr("nav.notifications"),
      category: "account",
    },
    {
      slug: "identity",
      label: tr("ui.settings.nameAndLogo"),
      category: "homelab",
    },
    {
      slug: "design",
      label: tr("ui.settings.lookAndLanguage"),
      category: "homelab",
    },
    { slug: "homelab", label: tr("wizard.settings.title"), category: "homelab" },
    ...(hostedVault || !authStore.modeDetected
      ? []
      : ([
          {
            slug: "secrets",
            label: tr("ui.settings.localSecrets"),
            category: "homelab",
          },
        ] satisfies SettingsTab[])),
    {
      slug: "agents",
      label: tr("settings.agents.title"),
      category: "connections",
    },
    ...(companionTab
      ? ([
          {
            slug: "companion",
            label: tr("ui.settings.companion"),
            category: "connections",
          },
        ] satisfies SettingsTab[])
      : []),
    ...(aiProvidersTab
      ? ([
          {
            slug: "ai-providers",
            label: tr("settings.aiProviders.title"),
            category: "connections",
          },
        ] satisfies SettingsTab[])
      : []),
    ...(hostedVault && authStore.modeDetected
      ? ([
          {
            slug: "vault",
            label: tr("ui.settings.vault"),
            category: "connections",
          },
        ] satisfies SettingsTab[])
      : []),
  ]);
  const hrefForTab = (slug: string) => settingsTabHref(slug as SettingsTabSlug);

  // Look & language: the first level is mode, finish and language; the rest
  // opens one step further.
  let designMore = $state(false);
  // Appearance card state. `deviceFinishChosen` mirrors whether this device holds
  // an explicit finish choice (section-4 tier 2); picking a finish sets it,
  // "Follow account" clears it and the account default (tier 3) shows again.
  let deviceFinishChosen = $state(false);

  let replaySetup = $state(false);
  function continueSetupReplay() {
    replaySetup = false;
    requestIntroductionStart({ tourOnly: true });
  }

  let stackIdentityLoading = $state(false);
  let stackIdentityLoaded = $state(false);
  let stackIdentityEditable = $state(false);
  let stackIdentityError = $state("");
  let stackIdentityValue = $state<StackIdentity | null>(null);

  async function loadStackIdentitySettings() {
    stackIdentityLoading = true;
    stackIdentityError = "";

    try {
      const response = await hydrateStackIdentityFromBackend();
      stackIdentityValue = response?.stack_identity ?? null;
      stackIdentityEditable = response?.editable ?? false;
      stackIdentityLoaded = true;
    } catch (err) {
      stackIdentityError =
        err instanceof Error
          ? err.message
          : tr("ui.settings.failedToLoadHomelabIdentity");
    } finally {
      stackIdentityLoading = false;
    }
  }

  async function handleIdentitySave(updated: StackIdentity) {
    stackIdentityError = "";

    try {
      const response = await saveStackIdentityToBackend(updated);
      stackIdentityValue = response.stack_identity ?? updated;
      stackIdentityEditable = response.editable;
      toast.success(tr("settings.saved"));
    } catch (err) {
      stackIdentityError =
        err instanceof Error
          ? err.message
          : tr("ui.settings.failedToSaveHomelabIdentity");
    }
  }

  const deploymentsController = createDeploymentsController();

  onDestroy(() => {
    deploymentsController.destroy();
  });

  onMount(() => {
    deviceFinishChosen = theme.hasDeviceFinish();
    void loadDataProfile();
    void loadStackIdentitySettings();
    void deploymentsController.loadDeployments();
  });

  // The probe asks the shell once. An aborted probe (a tab switch while it was in flight) is never
  // "unavailable": it goes back to idle and is asked again.
  let leaving = false;
  const probing = new AbortController();
  function runCompanionProbe() {
    if (leaving || !hasCompanionBridge()) return;
    companionProbe = "probing";
    void probeCompanion(probing.signal).then((available) => {
      if (leaving) return;
      companionProbe = available === null ? "idle" : available ? "yes" : "no";
    });
  }
  onMount(() => {
    if (hasCompanionBridge()) companionProbe = "idle";
    return () => {
      leaving = true;
      probing.abort();
    };
  });
  $effect(() => {
    if (companionProbe === "idle") runCompanionProbe();
  });
</script>

{#if replaySetup}
  <LazyView
    quiet
    load={loadSetupReplayDialog}
    props={{
      onContinue: continueSetupReplay,
      onDismiss: () => (replaySetup = false),
    }}
    onAbort={() => (replaySetup = false)}
  />
{/if}

<div class="mx-auto w-full max-w-5xl p-4 md:px-8 md:py-6" data-testid="settings-page">
  <SettingsShell
    title={tr("ui.settings.settings")}
    tabs={settingsTabs}
    categories={settingsCategories}
    current={activeTab}
    hrefFor={hrefForTab}
    tabsLabel={tr("ui.settings.settings")}
  >
    <div class="space-y-6">
      {#if activeTab === "account"}
        <SettingsAccountTab onReplaySetup={() => (replaySetup = true)} />
      {:else if activeTab === "identity"}
        <SettingsIdentityTab
          loading={stackIdentityLoading}
          loaded={stackIdentityLoaded}
          editable={stackIdentityEditable}
          error={stackIdentityError}
          value={stackIdentityValue}
          onSave={handleIdentitySave}
        />
      {:else if activeTab === "design"}
        <SettingsDesignTab
          {designMore}
          {deviceFinishChosen}
          onShowMore={() => (designMore = true)}
          onDeviceFinishChosenChange={(chosen) => (deviceFinishChosen = chosen)}
        />
      {:else if activeTab === "companion"}
        {#if companionTab}
          <LazyView load={loadCompanionSettings} />
        {/if}
      {:else if activeTab === "notifications"}
        <section id="notification-preferences">
          <div>
            <NotificationPreferences
              apiBase="/api/v1/notifications"
              locale={getLocale()}
            />
          </div>
        </section>
      {:else if activeTab === "agents"}
        <McpAgentsSection />
      {:else if activeTab === "ai-providers"}
        <LazyView load={loadAiProviderSettings} />
      {:else if (activeTab === "vault" || activeTab === "secrets") && !authStore.modeDetected}
        <!-- Which store this install has is known only once the deployment
             answered: neither is shown nor asked for its items before that. -->
        <p role="status" class="text-sm text-muted-foreground">
          {tr("common.loading")}
        </p>
      {:else if activeTab === "vault"}
        <SettingsSection id="vault" title={tr("ui.settings.vault")}>
          <!-- The kombify Vault is Cloud's (PLATFORM-ARCHITECTURE-TARGET.md). -->
          <SettingsDestinationRow
            label={tr("ui.stacksCreatingCreationLease.wallet")}
            href={cloudVaultHref()}
            readout=""
            external={true}
          />
        </SettingsSection>
      {:else if activeTab === "secrets"}
        <LazyView load={loadLocalSecrets} />
      {:else if activeTab === "homelab"}
        <SettingsHomelabTab
          controller={deploymentsController}
          {loadHomelabSettings}
        />
      {/if}
    </div>
  </SettingsShell>
</div>

{#if deploymentsController.transfer}
  <LazyView
    quiet
    load={loadStackTransferModal}
    props={{
      mode: deploymentsController.transfer.mode,
      kitDeploymentId: deploymentsController.transfer.deploymentId,
      onClose: deploymentsController.closeTransfer,
      onSuccess: deploymentsController.completeTransfer,
    }}
    onAbort={deploymentsController.closeTransfer}
  />
{/if}

<SettingsDeleteDeploymentModal controller={deploymentsController} />
