<script lang="ts">
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import { onDestroy, onMount } from "svelte";
  import {
    getAvailableLocales,
    getLocale,
    isLocale,
    setLocale,
    stateLabel,
    tr,
    trParts,
  } from "#lib/i18n.svelte.js";
  import {
    defaultIdentity,
    StackIdentityDisplay,
    StackIdentityEditor,
    stackIdentityEditorLabels,
    stackIdentityLabelFor,
  } from "#lib/components/open-core/index.js";
  import { NotificationPreferences } from "#lib/components/open-core/index.js";
  import FailureTelemetrySettingsRow from "#lib/components/settings/FailureTelemetrySettingsRow.svelte";
  import { hasLocalAiBridge } from "#lib/client/local-ai-bridge.js";
  import { features } from "#lib/stores/features.js";
  import {
    hasCompanionBridge,
    probeCompanion,
  } from "#lib/client/companion-bridge.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    applyOrphanCleanup,
    destroyStack,
    guardServersFromDestroyError,
    serverDispositionFromDestroyError,
    type ServerDisposition,
    isManagedDeployment,
    isModernDeployment,
    listKitDeployments,
    modernTeardownFromResult,
    homeAddressKeptFromResult,
    keptAddressFromDestroyError,
    offlineServersFromDestroyError,
    planOrphanCleanup,
    type KitDeployment,
    type ModernTeardownServer,
    type ModernTeardownStepState,
    type OfflineStackServer,
  } from "#lib/api/stacks.js";
  import { getJob } from "#lib/api/jobs.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { requestIntroductionStart } from "#lib/onboarding/introduction.js";
  import { cloudHref, cloudVaultHref } from "#lib/cloud-links.js";
  import { personName } from "#lib/person-name.js";
  import {
    dataProfileLabelKeys,
    dataProfileState,
    loadDataProfile,
  } from "#lib/data-profile/data-profile.js";
  import { ChevronDown, ChevronRight, ExternalLink } from "@lucide/svelte";
  import { theme, type Theme } from "#lib/stores/theme.js";
  import {
    dashboardPreset,
    dashboardOwnerKey,
  } from "#lib/stores/dashboardPreset.svelte.js";
  import {
    DASHBOARD_PRESETS,
    isPresetAvailable,
    type DashboardPresetId,
  } from "#lib/dashboard/presets.js";
  import {
    FINISHES,
    NAV_FLYOUT_PREFERENCES,
    type Finish,
  } from "@kombiverselabs/design/contract";
  import {
    OptionTiles,
    RecipeSwatch,
    SettingsRow,
    SettingsSection,
    SettingsShell,
    type SettingsCategory,
    type SettingsTab,
  } from "@kombiverselabs/ui/settings";
  import { SegmentedControl, Select } from "@kombiverselabs/ui/primitives";
  import {
    resolveSettingsTab,
    settingsTabHref,
    type SettingsTabSlug,
  } from "#lib/settings/tabs.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import Modal from "#lib/components/Modal.svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import McpAgentsSection from "#lib/components/settings/McpAgentsSection.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import { toast } from "#lib/stores/toast.js";
  import {
    shortcutsStore,
    shortcutsEnabled,
  } from "#lib/stores/shortcuts.js";
  import {
    hydrateStackIdentityFromBackend,
    saveStackIdentityToBackend,
    type StackIdentity,
  } from "#lib/stores/stackIdentity.js";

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
  const HELP_HREF = "https://docs.kombify.io/homelab";

  let replaySetup = $state(false);
  function continueSetupReplay() {
    replaySetup = false;
    requestIntroductionStart({ tourOnly: true });
  }

  // Appearance card state. `deviceFinish` mirrors whether this device holds
  // an explicit finish choice (section-4 tier 2); picking a finish sets it,
  // "Follow account" clears it and the account default (tier 3) shows again.
  let deviceFinishChosen = $state(false);
  const APPEARANCE_MODES: readonly Theme[] = ["dark", "light", "system"];
  const themePreference = theme.preference;
  const resolvedAppearance = theme.resolved;
  // The finish swatches render the real package recipes in miniature, so
  // they need the RESOLVED appearance the page is showing, not the `system`
  // preference — the same resolution the theme store applies to the root.
  const swatchAppearance = $derived($resolvedAppearance);

  function pickFinish(finish: Finish) {
    theme.setFinish(finish);
    deviceFinishChosen = true;
  }

  function followAccount() {
    theme.followAccountFinish();
    deviceFinishChosen = false;
  }

  let stackIdentityLoading = $state(false);
  let stackIdentityLoaded = $state(false);
  let stackIdentityEditable = $state(false);
  let stackIdentityError = $state("");
  let stackIdentityValue = $state<StackIdentity | null>(null);

  // Deployment deletion lives here, not on the dashboard: it is a deliberate,
  // confirmed action rather than a control the operator meets on every visit.
  // The homelab name: generated as "homelab" at creation time, so the owner
  // needs a way to set the name they actually use. It titles the dashboard.
  // The API distinguishes two states the card must not conflate: a 404 (no
  // homelab provisioned at all) and a legal `homelab: null` alongside existing
  // deployments (pre-backfill lanes, PocketBase-only self-host).

  let deployments = $state<KitDeployment[]>([]);
  /** Import or export of a stack specification, opened from its settings row. */
  let transfer = $state<{ mode: "import" | "export"; deploymentId?: string } | null>(null);
  let deploymentsLoading = $state(false);
  let deploymentsError = $state<string | null>(null);
  let deleteCandidate = $state<KitDeployment | null>(null);
  let deleteConfirmName = $state("");
  let deletingDeployment = $state(false);
  let deleteError = $state<string | null>(null);
  // Servers of the stack that stopped answering; the owner confirms them gone
  // in a second step, after the API asked for it.
  let offlineServers = $state<OfflineStackServer[]>([]);
  // The owner detached every one of them: the homelab goes on there, and only
  // its entry here is deleted.
  const detachedHome = $derived(
    offlineServers.length > 0 && offlineServers.every((server) => server.disconnected),
  );
  // The homelab goes on at a detached server and keeps its kombify.me address,
  // unless the owner says that this server is gone as well.
  let keptAddress = $state({ kept: false, releasable: false });
  let releaseAddress = $state(false);
  // What the backend says the deletion does to the servers, after it refused
  // a deletion whose dialog said the opposite; null while the page's own
  // reading of the homelab stands.
  let correctedDisposition = $state<ServerDisposition | null>(null);
  // A Modern Homelab is deleted by one job across its two servers; the dialog
  // follows it and shows per server what was removed and what is left.
  let modernJobId = $state<string | null>(null);
  let modernJobState = $state<"running" | "completed" | "failed" | null>(null);
  // The deletion waits for another operation of the homelab (a deploy) to end.
  let modernWaiting = $state(false);
  let modernTeardown = $state<ModernTeardownServer[]>([]);
  let modernAddressKept = $state(false);
  let modernPoll: ReturnType<typeof setTimeout> | null = null;
  const modernStateLabels: Record<ModernTeardownStepState, () => string> = {
    pending: () => tr("ui.settings.modernDelete.state.pending"),
    removed: () => tr("ui.settings.modernDelete.state.removed"),
    none: () => tr("ui.settings.modernDelete.state.none"),
    gone: () => tr("ui.settings.modernDelete.state.gone"),
    not_bound: () => tr("ui.settings.modernDelete.state.not_bound"),
    failed: () => tr("ui.settings.modernDelete.state.failed"),
  };
  // Why a step failed, in plain words; a reason without one says nothing more.
  const modernReasonLabels: Record<string, () => string> = {
    workload_removal_failed: () => tr("ui.settings.modernDelete.reason.workload_removal_failed"),
    link_step_failed: () => tr("ui.settings.modernDelete.reason.link_step_failed"),
    link_custody_unavailable: () => tr("ui.settings.modernDelete.reason.link_custody_unavailable"),
    member_revoke_incomplete: () => tr("ui.settings.modernDelete.reason.member_revoke_incomplete"),
    modern_node_mismatch: () => tr("ui.settings.modernDelete.reason.modern_node_mismatch"),
    modern_node_unavailable: () => tr("ui.settings.modernDelete.reason.modern_node_unavailable"),
    modern_cloud_apply_unrecorded: () =>
      tr("ui.settings.modernDelete.reason.modern_cloud_apply_unrecorded"),
    stackkits_link_unavailable: () => tr("ui.settings.modernDelete.reason.stackkits_link_unavailable"),
    // A server went silent, or came back, while the deletion waited: its
    // admission at the start refused it.
    server_absence_confirmation_required: () => tr("ui.settings.modernDelete.reason.serverChanged"),
    offline_removal_unconfirmed_server: () => tr("ui.settings.modernDelete.reason.serverChanged"),
    offline_removal_server_online: () => tr("ui.settings.modernDelete.reason.serverChanged"),
  };
  // A step nobody runs right now waits only while the job runs.
  const modernStepLabel = (state: ModernTeardownStepState) =>
    state === "pending" && modernJobState !== "running"
      ? tr("ui.settings.modernDelete.state.notStarted")
      : modernStateLabels[state]();
  // What the deletion does to the servers: a managed server is deleted with
  // its data at the provider; the owner's own servers stay, with the apps'
  // data on them (StackKits removes each app without its volumes).
  // The page only reads the homelab; the backend decides and refuses a
  // deletion whose dialog said the opposite (see confirmDelete).
  function serverDisposition(deployment: KitDeployment): ServerDisposition {
    if (correctedDisposition) return correctedDisposition;
    if (isModernDeployment(deployment)) return "kept";
    return isManagedDeployment(deployment) ? "deleted" : "kept";
  }
  function deleteDescription(deployment: KitDeployment): string {
    if (detachedHome)
      return tr("ui.settings.serverDetachedBody", {
        servers: offlineServers.map((server) => server.name).join(", "),
      });
    if (serverDisposition(deployment) === "deleted")
      return tr("ui.settings.thisDecommissionsTheManagedRuntime");
    if (isModernDeployment(deployment)) return tr("ui.settings.deleteBody.modern");
    return tr("ui.settings.deleteBody.ownServer");
  }
  // A finished Modern deletion: the apps' data stays only on a server that
  // was reached; a server confirmed gone or without its agent was not.
  function modernDoneBody(servers: ModernTeardownServer[]): string {
    const unreached = (server: ModernTeardownServer) =>
      server.link === "gone" || server.link === "not_bound";
    if (!servers.some(unreached)) return tr("ui.settings.modernDelete.doneBody");
    return servers
      .map((server) =>
        unreached(server)
          ? server.role === "home"
            ? tr("ui.settings.modernDelete.doneUnreached.home")
            : tr("ui.settings.modernDelete.doneUnreached.cloud")
          : server.role === "home"
            ? tr("ui.settings.modernDelete.doneKept.home")
            : tr("ui.settings.modernDelete.doneKept.cloud"),
      )
      .join(" ");
  }
  // The finished or stopped Modern deletion's failure, per server and step.
  // refused names the servers a refusal at the start of an attempt is about
  // (the job's destroy_admission_refusal), when nothing ran on them.
  function modernFailureMessage(
    servers: ModernTeardownServer[],
    jobReason?: string,
    refused: string[] = [],
  ): string {
    const failed = servers.flatMap((server) =>
      modernTeardownSteps(server)
        .filter((step) => step.state === "failed")
        .map((step) => `${step.label} (${modernRoleLabel(server.role)})`),
    );
    const guardRoles = servers
      .filter((server) => server.reason === "guard_update_required")
      .map((server) => modernRoleLabel(server.role));
    const guard =
      guardRoles.length === 0 && jobReason === "guard_update_required" ? refused : guardRoles;
    const reasons = [...new Set([...servers.map((server) => server.reason ?? ""), jobReason ?? ""])]
      .filter((reason) => reason in modernReasonLabels)
      .map((reason) => modernReasonLabels[reason]?.() ?? "");
    // The Guard text says what failed; the generic line is only for a
    // failure nothing else names.
    const summary =
      failed.length > 0
        ? [tr("ui.settings.modernDelete.failedItems", { items: failed.join(", ") })]
        : guard.length > 0
          ? []
          : [tr("ui.settings.deletionFailed")];
    return [
      ...summary,
      ...(guard.length > 0 ? [tr("stack.link.failed.guard", { server: guard.join(", ") })] : []),
      ...reasons,
      tr("ui.settings.modernDelete.retrySafe"),
    ].join(" ");
  }
  function admissionRefusalServers(result: unknown): string[] {
    const refusal = (result as { destroy_admission_refusal?: { servers?: unknown } } | null | undefined)
      ?.destroy_admission_refusal;
    return Array.isArray(refusal?.servers)
      ? refusal.servers.filter((server): server is string => typeof server === "string" && server !== "")
      : [];
  }
  const modernRoleLabel = (role: ModernTeardownServer["role"]) =>
    role === "home"
      ? tr("ui.settings.modernDelete.home")
      : tr("ui.settings.modernDelete.cloud");
  function modernTeardownSteps(server: ModernTeardownServer) {
    const steps: Array<{ id: string; label: string; state: ModernTeardownStepState }> = [];
    if (server.access) {
      steps.push({ id: "access", label: tr("ui.settings.modernDelete.access"), state: server.access });
    }
    steps.push({ id: "link", label: tr("ui.settings.modernDelete.link"), state: server.link });
    steps.push({ id: "apps", label: tr("ui.settings.modernDelete.apps"), state: server.workloads });
    return steps;
  }
  const deleteConfirmed = $derived(
    deleteCandidate !== null &&
      deleteConfirmName.trim() === (deleteCandidate?.name ?? "").trim(),
  );

  const fallbackIdentity = $derived({
    name: "",
    characterId: defaultIdentity.characterId,
    animationStyle: defaultIdentity.animationStyle,
    savedAt: null,
    animationEnabled: defaultIdentity.animationEnabled,
    iconStyle: defaultIdentity.iconStyle,
    glowColorOverride: defaultIdentity.glowColorOverride,
  });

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
        err instanceof Error ? err.message : tr("ui.settings.failedToLoadHomelabIdentity");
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
        err instanceof Error ? err.message : tr("ui.settings.failedToSaveHomelabIdentity");
    }
  }

  async function loadDeployments() {
    deploymentsLoading = true;
    deploymentsError = null;
    try {
      deployments = await listKitDeployments();
    } catch (err) {
      deploymentsError =
        parseApiError(err).message || tr("ui.settings.failedToLoadDeployments");
      deployments = [];
    } finally {
      deploymentsLoading = false;
    }
  }

  function openDeleteConfirm(deployment: KitDeployment) {
    if (deployment.demo_anchor) return;
    deleteCandidate = deployment;
    deleteConfirmName = "";
    deleteError = null;
    offlineServers = [];
    keptAddress = { kept: false, releasable: false };
    releaseAddress = false;
    correctedDisposition = null;
  }

  function cancelDelete() {
    if (deletingDeployment) return;
    // Closing while a Modern deletion runs only stops following it here; the
    // job continues on the servers.
    const followed = modernJobId !== null;
    stopModernPoll();
    deleteCandidate = null;
    deleteConfirmName = "";
    deleteError = null;
    offlineServers = [];
    if (followed) void loadDeployments();
  }

  function stopModernPoll() {
    if (modernPoll) clearTimeout(modernPoll);
    modernPoll = null;
    modernJobId = null;
    modernJobState = null;
    modernWaiting = false;
    modernTeardown = [];
    modernAddressKept = false;
  }

  async function followModernDeletion(jobId: string, name: string) {
    modernPoll = null;
    try {
      const job = await getJob(jobId);
      if (modernJobId !== jobId) return;
      modernTeardown = modernTeardownFromResult(job.result);
      modernAddressKept = homeAddressKeptFromResult(job.result);
      modernWaiting = job.wait_reason === "waiting_stack_execution";
      const state = (job.state ?? "").trim().toLowerCase();
      if (state === "completed") {
        modernJobState = "completed";
        toast.success(tr("settings.homelabRemoved", { name }));
        void loadDeployments();
        return;
      }
      if (["failed", "error", "cancelled", "canceled"].includes(state)) {
        modernJobState = "failed";
        modernWaiting = false;
        deleteError = modernFailureMessage(
          modernTeardown,
          job.reason_code,
          admissionRefusalServers(job.result),
        );
        return;
      }
    } catch {
      // A failed read leaves the deletion running; the next read shows it.
      if (modernJobId !== jobId) return;
    }
    modernPoll = setTimeout(() => void followModernDeletion(jobId, name), 2500);
  }

  async function confirmDelete() {
    const target = deleteCandidate;
    if (!target || deletingDeployment || !deleteConfirmed) return;
    deletingDeployment = true;
    deleteError = null;
    let jobAccepted = false;
    try {
      if (target.legacy) {
        const plan = await planOrphanCleanup(target.id);
        if (plan.candidates.length === 0) {
          throw new Error(
            plan.warnings?.[0] ||
              tr("ui.settings.thisEntryIsNotVerified"),
          );
        }
        await applyOrphanCleanup(plan.digest, target.id);
      } else {
        const accepted = await destroyStack(target.id, {
          confirmServerIds: offlineServers.map((server) => server.id),
          releaseAddress: keptAddress.releasable && releaseAddress,
          serverDisposition: serverDisposition(target),
        });
        jobAccepted = Boolean(accepted?.job_id);
        if (isModernDeployment(target) && accepted?.job_id) {
          if (modernPoll) clearTimeout(modernPoll);
          offlineServers = [];
          modernJobId = accepted.job_id;
          modernJobState = "running";
          void followModernDeletion(accepted.job_id, target.name);
          return;
        }
      }
      const removedName = target.name;
      deleteCandidate = null;
      deleteConfirmName = "";
      offlineServers = [];
      // An accepted job has only started: nothing is removed yet.
      toast.success(
        tr(jobAccepted ? "ui.settings.modernDelete.runningTitle" : "settings.homelabRemoved", {
          name: removedName,
        }),
      );
      await loadDeployments();
    } catch (err) {
      const parsed = parseApiError(err);
      const gone = offlineServersFromDestroyError(parsed.details);
      const outdated = guardServersFromDestroyError(parsed.details);
      const actual = serverDispositionFromDestroyError(parsed.details);
      if (actual) {
        // Nothing was changed: the dialog said the opposite of what the
        // deletion does to the servers. Show the right text and ask again.
        stopModernPoll();
        correctedDisposition = actual;
        offlineServers = [];
        deleteConfirmName = "";
        deleteError = tr("ui.settings.deleteBody.corrected");
      } else if (outdated.length > 0) {
        // Nothing was changed: an older Guard cannot remove the link.
        offlineServers = [];
        deleteError = tr("stack.link.failed.guard", {
          server: outdated.map((server) => server.name).join(", "),
        });
      } else if (gone.length > 0) {
        // Nothing was removed: show the offline servers (again, when one more
        // went silent after the first confirmation) and let the owner say they
        // are gone.
        offlineServers = gone;
        keptAddress = keptAddressFromDestroyError(parsed.details);
        deleteError = null;
      } else {
        // A confirmed server that reported again is no longer offline: the
        // stack is removed through its node, so the first step starts over.
        // A Modern refusal (home server not connected, the cloud's last
        // Apply unreported, StackKits too old) says why in the person's
        // language.
        offlineServers = [];
        const reason = (parsed.details as { reason_code?: unknown } | undefined)?.reason_code;
        deleteError =
          (typeof reason === "string" ? modernReasonLabels[reason]?.() : undefined) ||
          parsed.message ||
          tr("ui.settings.deletionFailed");
      }
    } finally {
      deletingDeployment = false;
    }
  }

  onDestroy(() => {
    if (modernPoll) clearTimeout(modernPoll);
  });

  onMount(() => {
    deviceFinishChosen = theme.hasDeviceFinish();
    void loadDataProfile();
    void loadStackIdentitySettings();
    void loadDeployments();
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

  const finishValue = theme.finish;
  const navFlyoutValue = theme.navFlyout;
  // "Follow account" is the first finish tile: chosen while this device holds no finish of its own.
  const FOLLOW_ACCOUNT = "account";
  const finishOptions = $derived([
    { value: FOLLOW_ACCOUNT, label: tr("ui.settings.followAccount") },
    ...FINISHES.map((finish) => ({ value: finish, label: finish })),
  ]);
  const modeItems = $derived([
    { value: "inherit", label: tr("appearance.inherit") },
    ...APPEARANCE_MODES.map((mode) => ({
      value: mode,
      label: tr(`appearance.${mode}`),
    })),
  ]);
  const dashboardOptions = $derived(
    DASHBOARD_PRESETS.filter((preset) =>
      isPresetAvailable(preset.id, { ownerKey: dashboardOwnerKey() }),
    ).map((preset) => ({ value: preset.id, label: preset.label })),
  );
  const languageOptions = $derived(
    getAvailableLocales().map((locale) => ({
      value: locale.code,
      label: locale.name,
    })),
  );
  function pickMode(value: string) {
    if (value === "inherit") theme.followDefaultTheme();
    else theme.set(value as Theme);
  }
  function pickFinishTile(value: string) {
    if (value === FOLLOW_ACCOUNT) followAccount();
    else pickFinish(value as Finish);
  }
  const navFlyoutLabels: Record<
    (typeof NAV_FLYOUT_PREFERENCES)[number],
    string
  > = $derived({
    auto: tr("ui.settings.followFinish"),
    flag: tr("ui.settings.flag"),
    overlap: tr("ui.settings.overlap"),
    tether: tr("ui.settings.tether"),
    float: tr("ui.settings.float"),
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

<!-- A row that leads one step further: the link carries the readout and the
     chevron (or the external mark) at the row's end. -->
{#snippet destination(
  label: string,
  href: string,
  readout: string = "",
  external: boolean = false,
  profile: { testId: string; res: string; ret: string; loc: string } | null = null,
)}
  <SettingsRow {label}>
    <a
      {href}
      target={external ? "_blank" : undefined}
      rel={external ? "noopener noreferrer" : undefined}
      aria-label={label}
      class="inline-flex min-h-11 items-center gap-2 rounded-md text-sm text-muted-foreground hover:text-foreground focus-visible:text-foreground"
      data-testid={profile?.testId}
      data-profile-res={profile?.res}
      data-profile-ret={profile?.ret}
      data-profile-loc={profile?.loc}
    >
      {#if readout}<span class="text-foreground">{readout}</span>{/if}
      {#if external}<ExternalLink size={16} aria-hidden="true" />{:else}<ChevronRight
          size={18}
          class="rtl:rotate-180"
          aria-hidden="true"
        />{/if}
    </a>
  </SettingsRow>
{/snippet}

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
    <SettingsSection id="account-profile" title={tr("ui.settings.profile")}>
      {#if personName()}
        <SettingsRow label={tr("ui.settings.name")}>
          <span class="text-sm" data-testid="settings-profile-name"
            >{personName()}</span
          >
        </SettingsRow>
      {/if}
      <SettingsRow label={tr("ui.settings.email")}>
        <span class="text-sm" data-testid="settings-profile-email"
          >{authStore.userEmail || tr("ui.settings.signedIn")}</span
        >
      </SettingsRow>
      {#if $dataProfileState.status === "resolved" && authStore.deploymentMode !== "saas"}
        <SettingsRow label={tr("dataProfile.label")}>
          <span
            class="text-sm"
            data-testid="data-profile-status"
            data-profile-res={$dataProfileState.profile.res}
            data-profile-ret={$dataProfileState.profile.ret}
            data-profile-loc={$dataProfileState.profile.loc}
            >{dataProfileLabelKeys($dataProfileState.profile)
              .map((key) => tr(key))
              .join(" · ")}</span
          >
        </SettingsRow>
      {:else if $dataProfileState.status === "resolved"}
        <!-- The profile is the account's: Cloud's Data & retention edits it. -->
        {@render destination(
          tr("dataProfile.label"),
          cloudHref("/dashboard/settings?tab=data"),
          dataProfileLabelKeys($dataProfileState.profile)
            .map((key) => tr(key))
            .join(" · "),
          true,
          {
            testId: "data-profile-status",
            res: $dataProfileState.profile.res,
            ret: $dataProfileState.profile.ret,
            loc: $dataProfileState.profile.loc,
          },
        )}
      {:else if $dataProfileState.status === "unresolved"}
        <SettingsRow label={tr("dataProfile.label")}>
          <span
            class="text-sm text-warning"
            role="status"
            data-testid="data-profile-status"
            data-profile-unresolved="true">{tr("dataProfile.unresolved")}</span
          >
        </SettingsRow>
      {/if}
      {#if authStore.deploymentMode === "saas" && authStore.isAuthenticated && authStore.currentUser?.sub.startsWith("auth0|")}
        {#key JSON.stringify([authStore.currentUser.sub, authStore.currentUser.tenantId, authStore.currentUser.orgId])}
          <FailureTelemetrySettingsRow />
        {/key}
      {/if}
    </SettingsSection>

    <SettingsSection id="account-setup" title={tr("ui.settings.setupAndHelp")}>
      <SettingsRow label={tr("setupReplay.restart")}>
        <Button
          variant="secondary"
          size="sm"
          testId="settings-repeat-setup"
          onclick={() => (replaySetup = true)}
        >
          {tr("ui.clientOnboarding.start")}
        </Button>
      </SettingsRow>
      <SettingsRow label={tr("introduction.restart")}>
        <Button
          variant="secondary"
          size="sm"
          testId="settings-replay-introduction"
          onclick={() => requestIntroductionStart({ tourOnly: true })}
        >
          {tr("ui.clientOnboarding.start")}
        </Button>
      </SettingsRow>
      {@render destination(tr("ui.settings.documentation"), HELP_HREF, "", true)}
      {@render destination(tr("ui.settings.creditsTrademarks"), "/credits")}
    </SettingsSection>
      {:else if activeTab === "identity"}
    <SettingsSection id="identity" title={tr("ui.settings.nameAndLogo")}>
      <div>
        {#if stackIdentityLoading}
          <p class="text-sm text-muted-foreground">{tr("ui.login.loading")}</p>
        {:else if stackIdentityEditable && stackIdentityLoaded}
          <StackIdentityEditor
            identity={stackIdentityValue ?? fallbackIdentity}
            labels={stackIdentityEditorLabels()}
            labelFor={stackIdentityLabelFor}
            locale={getLocale()}
            onSave={handleIdentitySave}
          />
        {:else if stackIdentityLoaded && stackIdentityValue}
          <StackIdentityDisplay
            identity={stackIdentityValue}
            labelFor={stackIdentityLabelFor}
          />
        {:else if stackIdentityLoaded}
          <p class="text-sm text-muted-foreground">
            {tr("ui.settings.noHomelabIdentityConfigured")}
          </p>
        {/if}

        {#if stackIdentityError}
          <ErrorCallout class="mt-3" message={stackIdentityError} />
        {/if}
      </div>
      {#if stackIdentityLoaded && !stackIdentityEditable}
        <!-- The identity is the account's: Cloud edits it. -->
        {@render destination(
          tr("ui.settings.editInCloud"),
          cloudHref("/dashboard/settings?tab=identity"),
          "",
          true,
        )}
      {/if}
    </SettingsSection>

      {:else if activeTab === "design"}
    <SettingsSection
      id="appearance"
      class="scroll-mt-6"
      title={tr("ui.settings.lookAndLanguage")}
    >
      <SettingsRow label={tr("ui.settings.mode")}>
        <SegmentedControl
          label={tr("ui.settings.appearanceMode")}
          items={modeItems}
          value={$themePreference ?? "inherit"}
          onchange={pickMode}
        />
      </SettingsRow>
      <SettingsRow label={tr("ui.settings.surface")} layout="stack">
        <OptionTiles
          label={tr("ui.settings.surfaceFinish")}
          name="settings-finish"
          columns={4}
          value={deviceFinishChosen ? $finishValue : FOLLOW_ACCOUNT}
          options={finishOptions}
          onchange={pickFinishTile}
        >
          {#snippet tile(option)}
            <!-- A miniature of the finish itself: the package's real plate and
                 selection recipes at a quarter scale (KOMBIFY-DESIGN-SYSTEM-STANDARD §6). -->
            <RecipeSwatch
              finish={option.value === FOLLOW_ACCOUNT
                ? $finishValue
                : (option.value as Finish)}
              appearance={swatchAppearance}
              size="sm"
            />
          {/snippet}
        </OptionTiles>
      </SettingsRow>
      <SettingsRow label={tr("settings.language")}>
        <Select
          label={tr("settings.language")}
          options={languageOptions}
          value={getLocale()}
          onchange={(code) => {
            if (isLocale(code)) setLocale(code);
          }}
        />
      </SettingsRow>
      {#if designMore}
      <SettingsRow label={tr("ui.settings.navigationPreview")}>
        <Select
          label={tr("ui.settings.navigationPreviewShape")}
          options={NAV_FLYOUT_PREFERENCES.map((shape) => ({
            value: shape,
            label: navFlyoutLabels[shape],
          }))}
          value={$navFlyoutValue}
          onchange={(shape) =>
            theme.setNavFlyout(
              shape as (typeof NAV_FLYOUT_PREFERENCES)[number],
            )}
        />
      </SettingsRow>
      <SettingsRow label={tr("ui.settings.dashboard")}>
        <Select
          label={tr("ui.settings.dashboardLayout")}
          options={dashboardOptions}
          value={dashboardPreset.current}
          onchange={(preset) =>
            dashboardPreset.set(preset as DashboardPresetId)}
        />
      </SettingsRow>
      <SettingsRow
        label={tr("shortcuts.switchLabel")}
        for="settings-shortcuts-switch"
      >
        <Switch
          id="settings-shortcuts-switch"
          testId="settings-shortcuts-switch"
          checked={$shortcutsEnabled}
          onchange={(next) => shortcutsStore.setEnabled(next)}
          onText={tr("switch.on")}
          offText={tr("switch.off")}
        />
      </SettingsRow>
      {:else}
        <div>
          <Button
            variant="ghost"
            size="sm"
            testId="settings-design-more"
            onclick={() => (designMore = true)}
          >
            {tr("ui.settings.more")}
            <ChevronDown class="size-4" aria-hidden="true" />
          </Button>
        </div>
      {/if}
    </SettingsSection>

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
      {@render destination(
        tr("ui.stacksCreatingCreationLease.wallet"),
        cloudVaultHref(),
        "",
        true,
      )}
    </SettingsSection>
      {:else if activeTab === "secrets"}
    <LazyView load={loadLocalSecrets} />
      {:else if activeTab === "homelab"}
    <SettingsSection id="homelab-settings" title={tr("wizard.settings.title")}>
      <LazyView load={loadHomelabSettings} />
    </SettingsSection>

    <SettingsSection id="homelab-transfer" title={tr("ui.common.importExport")}>
      <div data-testid="stack-transfer-settings">
        {#each deployments as deployment (deployment.id)}
          <SettingsRow label={deployment.name}>
            <Button
              variant="secondary"
              testId="stack-export-button"
              onclick={() => (transfer = { mode: "export", deploymentId: deployment.id })}
            >
              {tr("ui.homelab.export")}
            </Button>
          </SettingsRow>
        {/each}
        <SettingsRow label={tr("ui.homelab.importSpec")}>
          <Button
            variant="secondary"
            testId="stack-import-button"
            onclick={() => (transfer = { mode: "import" })}
          >
            {tr("ui.importExportModal.import")}
          </Button>
        </SettingsRow>
      </div>
    </SettingsSection>

    {#if deploymentsLoading || deploymentsError || deployments.length > 0}
    <SettingsSection
      id="danger-zone"
      title={tr("ui.settings.dangerZone")}
      tone="danger"
    >
      <div data-testid="settings-delete-deployment-card">
        {#if deploymentsLoading}
          <p class="text-sm text-muted-foreground">
            {tr("ui.settings.loadingDeployments")}
          </p>
        {:else if deploymentsError}
          <ErrorCallout
            message={deploymentsError}
            onRetry={() => void loadDeployments()}
          />
        {:else}
          {#each deployments as deployment (deployment.id)}
            <SettingsRow
              label={deployment.name}
              description={stateLabel(
                deployment.state || deployment.status || "unknown",
              )}
            >
              <Button
                variant="destructive"
                testId="settings-delete-deployment-button"
                onclick={() => openDeleteConfirm(deployment)}
                disabled={deployment.demo_anchor || deletingDeployment}
                ariaLabel={deployment.demo_anchor
                  ? tr("ui.settings.theDemoDeploymentIsProtected")
                  : tr("ui.settings.deleteThisDeployment")}
              >
                {tr("settings.remove")}
              </Button>
            </SettingsRow>
          {/each}
        {/if}
      </div>
    </SettingsSection>
    {/if}
      {/if}
    </div>
  </SettingsShell>
</div>

{#if transfer}
  <LazyView
    quiet
    load={loadStackTransferModal}
    props={{
      mode: transfer.mode,
      kitDeploymentId: transfer.deploymentId,
      onClose: () => (transfer = null),
      onSuccess: (result: { jobId: string; kitDeploymentId: string }) => {
        transfer = null;
        goto(
          `/stacks/creating?job_id=${encodeURIComponent(result.jobId)}&stack_id=${encodeURIComponent(result.kitDeploymentId)}`,
        );
      },
    }}
    onAbort={() => (transfer = null)}
  />
{/if}

{#if deleteCandidate}
  <Modal
    title={modernJobState === "completed"
      ? tr("settings.homelabRemoved", { name: deleteCandidate.name })
      : modernJobState === "failed"
        ? tr("ui.settings.modernDelete.failedTitle", { name: deleteCandidate.name })
        : modernJobState === "running"
          ? tr("ui.settings.modernDelete.runningTitle", { name: deleteCandidate.name })
          : tr("ui.settings.deleteNamed", { name: deleteCandidate.name })}
    description={modernJobState === "completed"
      ? modernDoneBody(modernTeardown)
      : deleteDescription(deleteCandidate)}
    onClose={cancelDelete}
    maxWidth="md"
    role="alertdialog"
    tone={modernJobState === "completed" ? "default" : "danger"}
    testId="settings-delete-deployment-modal"
  >
    {#if modernJobState === null}
      <label
        class="mb-1 block text-sm text-muted-foreground"
        for="settings-delete-deployment-name"
      >
        {trParts("ui.settings.typeToConfirm")[0]}<span class="font-medium text-foreground"
          >{deleteCandidate.name}</span
        >{trParts("ui.settings.typeToConfirm")[1]}
      </label>
      <input
        id="settings-delete-deployment-name"
        class="mb-4 w-full rounded-lg border border-border bg-input px-3 py-2 text-foreground"
        data-testid="settings-delete-deployment-input"
        bind:value={deleteConfirmName}
        autocomplete="off"
        data-autofocus
      />
    {/if}

    {#if modernJobState === "running" && modernWaiting}
      <p class="mb-3 text-sm text-muted-foreground" data-testid="settings-delete-modern-waiting">
        {tr("ui.settings.modernDelete.waiting")}
      </p>
    {/if}

    {#if modernTeardown.length > 0}
      <div
        class="mb-4 rounded-lg border border-border bg-muted/40 p-3"
        data-testid="settings-delete-modern-servers"
      >
        <p class="text-sm font-medium text-foreground">
          {tr("ui.settings.modernDelete.heading")}
        </p>
        {#each modernTeardown as server (server.role)}
          <div class="mt-3" data-testid={`settings-delete-modern-${server.role}`}>
            <p class="text-sm font-medium text-foreground">
              {modernRoleLabel(server.role)}
            </p>
            <dl class="mt-1 grid grid-cols-[minmax(0,1fr)_auto] gap-x-3 gap-y-1 text-sm">
              {#each modernTeardownSteps(server) as step (step.id)}
                <dt class="text-muted-foreground">{step.label}</dt>
                <dd
                  class="text-end {step.state === 'removed'
                    ? 'text-success'
                    : step.state === 'failed'
                      ? 'text-destructive'
                      : step.state === 'gone' || step.state === 'not_bound'
                        ? 'text-warning'
                        : 'text-muted-foreground'}"
                  data-state={step.state}
                >
                  {modernStepLabel(step.state)}
                </dd>
              {/each}
            </dl>
          </div>
        {/each}
      </div>
    {/if}

    {#if modernJobState === "completed" && modernAddressKept}
      <p class="mb-4 text-sm text-muted-foreground" data-testid="settings-delete-address-kept">
        {tr("ui.settings.serverDetachedAddressKept")}
      </p>
    {/if}

    {#if offlineServers.length > 0}
      <div
        class="mb-4 rounded-lg border border-border bg-muted/40 p-3"
        data-testid="settings-delete-offline-servers"
      >
        <p class="text-sm font-medium text-foreground">
          {detachedHome
            ? tr("ui.settings.serverDetachedTitle")
            : tr("ui.settings.serverGoneTitle")}
        </p>
        {#if !detachedHome}
          <p class="mt-1 text-sm text-muted-foreground">
            {tr("ui.settings.serverGoneBody", {
              servers: offlineServers.map((server) => server.name).join(", "),
            })}
          </p>
        {/if}
        {#if keptAddress.kept}
          <p class="mt-1 text-sm text-muted-foreground" data-testid="settings-delete-address-kept">
            {tr("ui.settings.serverDetachedAddressKept")}
          </p>
          {#if keptAddress.releasable}
            <label class="mt-3 flex items-start gap-2 text-sm text-foreground">
              <input
                type="checkbox"
                class="mt-0.5"
                data-testid="settings-delete-release-address"
                bind:checked={releaseAddress}
                disabled={deletingDeployment}
              />
              <span>
                {tr("ui.settings.serverDetachedReleaseAddress")}
                <span class="block text-muted-foreground">
                  {tr("ui.settings.serverDetachedReleaseAddressHint")}
                </span>
              </span>
            </label>
          {/if}
        {/if}
      </div>
    {/if}

    {#if deleteError}
      <ErrorCallout message={deleteError} />
    {/if}

    {#snippet footer()}
      <Button
        variant="secondary"
        testId="settings-delete-deployment-close"
        onclick={cancelDelete}
        disabled={deletingDeployment}
      >
        {modernJobState === null
          ? tr("ui.importExportModal.cancel")
          : tr("ui.common.close")}
      </Button>
      {#if modernJobState !== "completed"}
        <Button
          variant="destructive"
          testId="settings-delete-deployment-confirm"
          onclick={confirmDelete}
          disabled={deletingDeployment || modernJobState === "running" || !deleteConfirmed}
        >
          {deletingDeployment || modernJobState === "running"
            ? tr("ui.settings.deleting")
            : offlineServers.length > 0 && !detachedHome
              ? tr("ui.settings.removeWithoutServer")
              : modernJobState === "failed"
                ? tr("common.retry")
                : tr("settings.remove")}
        </Button>
      {/if}
    {/snippet}
  </Modal>
{/if}
