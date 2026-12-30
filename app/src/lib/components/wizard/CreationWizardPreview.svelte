<script lang="ts">
  import { tick } from "svelte";
  import { replaceSettings, setupConflicts } from "#lib/wizard/setup-decisions.js";
  import { provideWizardValidation } from "#lib/wizard/validation-context.js";
  import { ORIGIN_FIELD, setupConflictMessage } from "#lib/creation/core/validation.js";
  import { smartHomeOriginOpen } from "./creation-goal-card/smart-home-mail-setup.js";
  import { ArrowLeft, RotateCcw } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import LanguageSwitcher from "#lib/components/ui/LanguageSwitcher.svelte";
  import {
    createDefaultConfig,
    CANONICAL_USE_CASE_GOALS,
    selectedCanonicalUseCasesFromGoals,
  } from "#lib/wizard/index.js";
  import {
    loadPreviewUseCaseCatalog,
    type UseCaseCatalogView,
  } from "#lib/api/useCaseCatalog.js";
  import {
    CREATION_PROCESSES,
    creationShownSteps,
    creationStepKey,
    creationStepNumber,
    type CreationStepKey,
  } from "#lib/creation/core/index.js";
  import {
    setAccessModeValue,
    setAudienceValue,
    setHouseholdPeopleValue,
    setHouseholdProfileValue,
  } from "#lib/creation/frame/setters.js";
  import type { CreationStackChoices, CreationStage } from "#lib/wizard/creationGoals.js";
  import { GoalProgress } from "#lib/wizard/goal-progress.js";
  import type { GoalConfigKey } from "#lib/wizard/index.js";
  import { STACK_DEFAULT_BOOTSTRAP_LEVEL } from "#lib/wizard/types.js";
  import CreationGoalSummary from "./creation-page-frame/CreationGoalSummary.svelte";
  import { buildStepSummaries, buildSurfaceSteps } from "./creation-page-frame/frame-helpers.js";
  import Stepper from "./Stepper.svelte";
  import UsersStep from "./steps/UsersStep.svelte";
  import AccessStep from "./steps/AccessStep.svelte";
  import CreationGoals from "./CreationGoals.svelte";
  import BlueprintGallery from "./blueprint/BlueprintGallery.svelte";
  import BlueprintSetup from "./blueprint/BlueprintSetup.svelte";
  import type { BlueprintGalleryView } from "#lib/api/blueprint.js";
  import type { BlueprintReport } from "#lib/api/blueprintReport.js";
  import { reconcileCreationProfiles } from "#lib/wizard/creationTemplates.js";
  import CloudDataConsent from "./CloudDataConsent.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import InfoTip from "./InfoTip.svelte";
  import ThemeToggle from "../ui/ThemeToggle.svelte";
  import PlatformStep from "./steps/PlatformStep.svelte";
  import type {
    BlueprintProfile,
    PlatformService,
  } from "#lib/api/useCaseCatalog.js";
  import ServerStep from "./steps/ServerStep.svelte";
  import OwnerAccessGuide from "./owner/OwnerAccessGuide.svelte";
  import HouseholdAppPicker from "./owner/HouseholdAppPicker.svelte";
  import { NEW_SERVER_CREATION_HREF } from "#lib/server-links.js";
  import { appCreationContext } from "#lib/creation/app-context.svelte.js";
  import { provideCreationContext } from "#lib/creation/context.js";

  let {
    catalogTag = "latest",
    look = "",
  }: {
    catalogTag?: string;
    /** A named sandbox state for a local look, e.g. "cloud-data". */
    look?: string;
  } = $props();
  const embedded = typeof window !== "undefined" && window.parent !== window;
  // Sandbox sample of a Modern Homelab distribution that puts an app with
  // its data on the cloud server; no recommendation is requested.
  let lookConsent = $state<Record<string, boolean>>({});
  provideCreationContext(appCreationContext());
  // The tiles of exactly one StackKits release: the repin renders the same
  // response the runtime API serves into static/preview-catalogs/<tag>.json.
  let catalog = $state(new Map<string, UseCaseCatalogView>());
  let platform = $state<PlatformService[]>([]);
  let blueprintProfiles = $state<BlueprintProfile[]>([]);
  const family = $derived(blueprintProfiles.find((p) => p.id === "family"));
  let previewLowered = $state(false);
  let releaseTag = $state<string | undefined>(undefined);
  $effect(() => {
    const tag = catalogTag;
    let cancelled = false;
    void loadPreviewUseCaseCatalog(tag).then((loaded) => {
      if (cancelled) return;
      catalog = loaded.views;
      platform = loaded.platform ?? [];
      blueprintProfiles = loaded.profiles ?? [];
      reconcileCreationProfiles(config, blueprintProfiles);
      releaseTag = loaded.release?.tag;
    });
    return () => {
      cancelled = true;
    };
  });
  function initialConfig() {
    const config = createDefaultConfig();
    const goals = Object.fromEntries(
      CANONICAL_USE_CASE_GOALS.map((goal) => [goal, goal === "files"]),
    ) as NonNullable<typeof config.goals>;
    goals.everything = false;
    config.goals = goals;
    return config;
  }
  let config = $state(initialConfig());
  // Match a new home's five steps. Choosing and configuring live in Goals.
  // Platform services follow the access choice inside the same step.
  const process = CREATION_PROCESSES.stack;
  const order = creationShownSteps(process);
  let current = $state<CreationStepKey>("goals");
  let goalsStage = $state<CreationStage>("pick");
  let editingGoal = $state<string>();
  const progress = new GoalProgress();
  function changeGoal(goal: GoalConfigKey, selected: boolean) {
    if (!selected) progress.forget(goal);
    if (config.goals) config.goals[goal] = selected;
  }
  const stackChoices = $derived<CreationStackChoices>({
    progress,
    bootstrapLevel: STACK_DEFAULT_BOOTSTRAP_LEVEL,
    bare: false, editingGoal, accessMode: config.network.accessMode,
  });
  let platformOpen = $state(false);
  let serverReady = $state(true);
  let visited = $state<CreationStepKey[]>(["goals"]);
  const hasGoals = $derived(selectedCanonicalUseCasesFromGoals(config.goals).length > 0);
  let page = $state<HTMLElement>();
  const issues = $derived([
    ...setupConflicts(config).map((field) => ({
      field, message: tr(setupConflictMessage(field)),
    })),
    ...(smartHomeOriginOpen(config, catalog.get("smart-home"))
      ? [{ field: ORIGIN_FIELD as typeof ORIGIN_FIELD, message: tr("wizard.goals.smartHome.originOpen") }]
      : []),
  ]);
  const revealDecision = provideWizardValidation({
    attempted: true,
    get issues() { return issues; },
  });
  const numberOf = (key: CreationStepKey) => creationStepNumber(key, order);
  const steps = $derived(buildSurfaceSteps(order, process));
  const position = $derived(numberOf(current));
  const summaries = $derived(
    buildStepSummaries(
      config,
      visited.filter((key) => key !== "server" || serverReady),
      numberOf,
    ),
  );

  function move(target: number, back = false) {
    const key = creationStepKey(target, order);
    if (!key) return;
    if (current === "goals" && key !== "goals" && issues.length) {
      goalsStage = "configure";
      void revealDecision(() => page).then((field) => field?.focus());
      return;
    }
    if (!visited.includes(key)) visited.push(key);
    current = key;
    goalsStage = key === "goals" && back && hasGoals ? "configure" : "pick";
    platformOpen = key === "access" && back && platform.length > 0;
  }
  function next() {
    if (current === "goals" && goalsStage === "pick" && hasGoals) {
      goalsStage = "configure";
    } else if (current === "access" && !platformOpen && platform.length) {
      platformOpen = true;
    } else {
      move(position + 1);
    }
  }
  function back() {
    if (current === "goals" && goalsStage === "configure") {
      goalsStage = "pick";
    } else if (platformOpen) {
      platformOpen = false;
    } else {
      move(position - 1, true);
    }
  }
  function reset() {
    progress.forget("everything");
    editingGoal = undefined;
    config = initialConfig();
    reconcileCreationProfiles(config, blueprintProfiles);
    previewLowered = false;
    lookConsent = {};
    serverReady = true;
    visited = ["goals"];
    move(1);
  }
  // The sandbox keeps its answers in memory only.
  const edited = () => {};
</script>

<div class="creation-preview-page" bind:this={page}>
  <nav class="preview-navigation" class:embedded aria-label={tr("wizard.preview.navigation")}>
    {#if !embedded}
      <a href={NEW_SERVER_CREATION_HREF} aria-label={tr("wizard.preview.back")}>
        <ArrowLeft size={16} aria-hidden="true" />
        <span>{tr("wizard.preview.back")}</span>
      </a>
    {:else}
      <span class="preview-title">{tr("wizard.preview.label")}</span>
    {/if}
    <aside class="preview-notice" role="note" data-testid="preview-release">
      <span>{tr("wizard.preview.sandboxShort")}</span>
      {#if releaseTag}
        <bdi>{tr("wizard.preview.release", { tag: releaseTag })}</bdi>
      {/if}
      <InfoTip
        topic={tr("wizard.preview.label")}
        text={tr("wizard.preview.sandboxNotice")}
      />
    </aside>
    <div class="preview-actions">
      <ThemeToggle />
      <button
        type="button"
        aria-label={tr("wizard.preview.reset")}
        onclick={reset}
      >
        <RotateCcw size={16} aria-hidden="true" />
        <span>{tr("wizard.preview.reset")}</span>
      </button>
      <LanguageSwitcher label={tr("wizard.preview.language")} />
    </div>
  </nav>
  <Stepper
    {steps}
    dense
    currentStep={position}
    reachableSteps={steps.filter((step) => step.id !== position).map((step) => step.id)}
    stepSummaries={summaries}
    showDeploy={false}
    innerBack={current === "goals" && goalsStage === "configure"}
    onprev={back}
    onnext={next}
    onselect={move}
  />
  {#if current === "login"}
    <div class="mx-auto max-w-4xl space-y-5" tabindex="-1">
      <CreationGoalSummary
        {config} {catalog} {stackChoices} example
        onremoveinterest={(goal) => changeGoal(goal, false)}
        onedit={async (id) => {
          editingGoal = id;
          move(numberOf("goals"), true);
          await tick();
          if (editingGoal === id) editingGoal = undefined;
        }}
      />
      <h2 class="text-2xl font-semibold tracking-tight">{tr("wizard.login.setup.title")}</h2>
      <div class="grid gap-2 sm:grid-cols-3">
        {#each steps as step (step.id)}
          {#if step.key !== "goals" && step.key !== "login"}
            <button
              type="button"
              class="review-choice rounded-xl border border-border p-3 text-start hover:bg-muted"
              onclick={() => move(step.id)}
            >
              <strong>{step.label}</strong>
              {#if summaries[step.id]}<span>{summaries[step.id]}</span>{/if}
            </button>
          {/if}
        {/each}
      </div>
      <OwnerAccessGuide
        route={config.serverProvisioning.mode === "kombify-cloud" ? "managed" : config.network.accessMode}
        planning
      />
      <p class="text-sm text-muted-foreground">{tr("wizard.preview.sandboxNotice")}</p>
    </div>
  {:else if current === "users"}
    <div class="mx-auto max-w-4xl" data-testid="preview-household">
      <UsersStep
        {config}
        householdProfile={config.household?.profile}
        peopleDrafts={config.household?.people ?? []}
        onAudienceChange={(key, value) => setAudienceValue(config, key, value, edited)}
        onHouseholdProfileChange={(profile) => setHouseholdProfileValue(config, profile, edited)}
        onPeopleDraftsChange={(people) => setHouseholdPeopleValue(config, people, edited)}
      />
      <HouseholdAppPicker name="Alex" current={["files"]} />
    </div>
  {:else if current === "access"}
    {#if platformOpen && platform.length}
      <div data-testid="platform-step">
        <PlatformStep bind:config services={platform} managedAddress />
      </div>
    {:else}
      <div class="mx-auto max-w-4xl">
        <AccessStep
          {config}
          onAccessModeSelect={(mode) => setAccessModeValue(config, mode, edited)}
          onDomainBaseChange={(domain) => (config.network.domainBase = domain)}
        />
      </div>
    {/if}
  {:else if current === "server"}
    <ServerStep bind:config reviewMode={true} onselectionchange={(ready) => (serverReady = ready)} />
  {:else if look === "configuration-gallery"}
    <!-- Read-only sandbox preview of the Configuration Gallery surface. -->
    {@const sampleRootDigest = "sha256:" + "a".repeat(64)}
    {@const sampleForkDigest = "sha256:" + "b".repeat(64)}
    {@const sampleRevokedDigest = "sha256:" + "c".repeat(64)}
    {@const sampleGallery: BlueprintGalleryView = {
      available: true,
      cli_version: "0.72.33",
      trust: {
        sequence: 5,
        issuedAt: "2026-12-28T10:00:00Z",
        expiresAt: "2027-01-04T10:00:00Z",
        ageSeconds: 420,
        fresh: true,
      },
      profiles: blueprintProfiles,
      entries: [
        {
          policy: "stackkit.blueprint-trust/v1",
          curator: "sha256:" + "9".repeat(64),
          digest: sampleRootDigest,
          state: "listed",
          status: "listed",
          publication: {
            apiVersion: "stackkit.blueprint-publication/v1",
            publisher: "homes",
            id: "family",
            version: "1.0.0",
            license: "CC-BY-4.0",
            blueprintDigest: "sha256:" + "1".repeat(64),
          },
        },
        {
          policy: "stackkit.blueprint-trust/v1",
          curator: "sha256:" + "9".repeat(64),
          digest: sampleForkDigest,
          state: "listed",
          status: "listed",
          publication: {
            apiVersion: "stackkit.blueprint-publication/v1",
            publisher: "neighbors",
            id: "family-media",
            version: "1.2.0",
            license: "CC-BY-4.0",
            blueprintDigest: "sha256:" + "2".repeat(64),
            forkOf: sampleRootDigest,
          },
          ancestors: [
            {
              apiVersion: "stackkit.blueprint-publication/v1",
              publisher: "homes",
              id: "family",
              version: "1.0.0",
              license: "CC-BY-4.0",
              blueprintDigest: "sha256:" + "1".repeat(64),
            },
          ],
        },
        {
          policy: "stackkit.blueprint-trust/v1",
          curator: "sha256:" + "9".repeat(64),
          digest: sampleRevokedDigest,
          state: "revoked",
          status: "revoked",
          publication: {
            apiVersion: "stackkit.blueprint-publication/v1",
            publisher: "legacy-lab",
            id: "family-old",
            version: "0.9.0",
            license: "MIT",
            blueprintDigest: "sha256:" + "3".repeat(64),
          },
        },
      ],
    }}
    {@const sampleReport: BlueprintReport = {
      apiVersion: "stackkit.blueprint-preview/v1",
      kind: "BlueprintPreview",
      cliVersion: "0.72.33",
      status: "ready",
      kit: "basement-kit",
      newHome: true,
      execution: { mode: "local", dispatch: "cli" },
      choices: [
        {
          group: "files",
          workload: "files",
          alternative: "nextcloud",
          required: true,
          disposition: "add",
          status: "ready",
          nodeRef: "home",
          setupLevel: "identity",
          issues: [],
          fit: {
            support: "supported",
            modules: [],
            evidence: [],
            interactions: [],
            gaps: [],
          },
        },
        {
          group: "photos",
          workload: "photos",
          alternative: "immich",
          required: true,
          disposition: "add",
          status: "ready",
          nodeRef: "home",
          setupLevel: "identity",
          issues: [],
          fit: {
            support: "compatible-by-composition",
            modules: [],
            evidence: [],
            interactions: [],
            gaps: [
              {
                id: "gap:photos:restore:unproven",
                code: "restore_unproven",
                message: "restore unproven",
                acceptance: "not-allowed",
                repairs: [],
              },
            ],
          },
        },
      ],
      issues: [],
      effects: [],
      changes: [
        { op: "add", path: "/workloads/files" },
        { op: "add", path: "/workloads/photos" },
      ],
      binding: {
        apiVersion: "stackkit.binding/v1",
        kind: "DeploymentBinding",
        kit: "basement-kit",
        setupLevel: "identity",
        nodes: { home: { roles: ["controller", "worker"] } },
        placements: {},
        storage: {},
        capabilities: [],
        credentialSlots: {},
        coLocations: [],
        omit: { roles: [], groups: [], workloads: [], preferences: [] },
        consents: [],
      },
      fit: {
        support: "compatible-by-composition",
        release: "0.72.33",
        evidenceRelease: "0.72.33",
        platforms: [],
        load: [],
      },
      publication: {
        sequence: 5,
        issuedAt: "2026-12-28T10:00:00Z",
        expiresAt: "2027-01-04T10:00:00Z",
        ageSeconds: 420,
        fresh: true,
        policy: "stackkit.blueprint-trust/v1",
        curator: "sha256:" + "9".repeat(64),
        digest: sampleForkDigest,
        state: "listed",
        status: "listed",
        publication: {
          apiVersion: "stackkit.blueprint-publication/v1",
          publisher: "neighbors",
          id: "family-media",
          version: "1.2.0",
          license: "CC-BY-4.0",
          blueprintDigest: "sha256:" + "2".repeat(64),
          forkOf: sampleRootDigest,
        },
        ancestors: [
          {
            apiVersion: "stackkit.blueprint-publication/v1",
            publisher: "homes",
            id: "family",
            version: "1.0.0",
            license: "CC-BY-4.0",
            blueprintDigest: "sha256:" + "1".repeat(64),
          },
        ],
      },
      approval: {
        digest: "sha256:" + "f".repeat(64),
        binds: { plan: "sha256:" + "e".repeat(64) },
      },
    }}
    <div class="mx-auto max-w-6xl">
      <BlueprintGallery
        gallery={sampleGallery}
        targets={[
          { id: "server:home", label: "Home Server (local)", target: { server_id: "home" } },
        ]}
        initialReport={sampleReport}
        initialSourceLabel="neighbors/family-media@1.2.0"
        onhandoff={() => {}}
        onpreview={async () => sampleReport}
      />
    </div>
  {:else if look === "blueprint-setup" && goalsStage === "pick" && family}
    <!-- A read-only sandbox illustration. The apps come from the selected
         release. No file, approval or server binding enters this preview. -->
    <div
      class="rounded-xl border border-border bg-card p-4 text-[13px] leading-relaxed"
    >
      <BlueprintSetup
        limit={{
          level: "clean",
          stackFrom: "identity",
          apps: [...family.blueprintGoals, ...(family.optionalWorkloads ?? [])]
            .sort()
            .map((workload) => ({
              workload,
              group: workload.split("-")[0]!,
              from: "identity" as const,
            })),
        }}
        localDefault={previewLowered ? "clean" : undefined}
        oncheck={() => (previewLowered = true)}
      />
    </div>
  {:else}
    <CreationGoals
      bind:config
      {catalog}
      {stackChoices}
      {blueprintProfiles}
      stage={goalsStage}
      onstagechange={(stage) => (goalsStage = stage)}
      reviewMode={true}
      onGoalChange={changeGoal}
      onSettingChange={(goal, setting, value) => {
        replaceSettings(config, goal, {
          ...config.useCaseSettings?.[goal],
          [setting]: value,
        });
      }}
    />
    {#if look === "cloud-data" || look === "cloud-data-home-unfit"}
      <div class="preview-cloud-data">
        <CloudDataConsent
          placements={[
            {
              key: "dev",
              placement: "dev",
              workload: "dev",
              goal: "dev",
              app: "Forgejo",
              server: "Cloud VPS",
            },
            {
              key: "wiki",
              placement: "wiki",
              workload: "wiki",
              goal: "wiki",
              app: "DokuWiki",
              server: "Cloud VPS",
            },
          ]}
          consent={lookConsent}
          onchange={(key, keep) =>
            (lookConsent = { ...lookConsent, [key]: keep })}
        />
        {#if look === "cloud-data-home-unfit"}
          <div class="preview-cloud-data-notice">
            <ErrorCallout
              tone="warning"
              title={tr("placement.cloudData.homeUnfit.title")}
              message={tr("placement.cloudData.homeUnfit.body")}
              testId="cloud-data-notice"
            />
          </div>
        {/if}
      </div>
    {/if}
  {/if}
</div>

<style>
  .preview-cloud-data {
    margin-top: 24px;
  }
  .preview-cloud-data-notice {
    margin-top: 16px;
  }
  .creation-preview-page {
    padding: clamp(8px, 1.3dvh, 20px) clamp(14px, 2vw, 32px);
    container: preview-page / inline-size;
    width: 100%;
    min-width: 0;
  }
  .preview-navigation,
  .preview-actions {
    display: flex;
    align-items: center;
    gap: 16px;
  }
  .preview-navigation {
    justify-content: space-between;
    margin-bottom: 8px;
    flex-wrap: wrap;
    gap: 6px 16px;
    font-size: 12px;
    color: var(--muted-foreground);
  }
  a,
  button {
    display: inline-flex;
    align-items: center;
    gap: 7px;
    min-height: 36px;
  }
  button {
    cursor: pointer;
  }
  button.review-choice {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
  }
  .preview-actions :global(select) {
    padding: 7px;
    color: var(--foreground);
    background: var(--card);
    border: 1px solid var(--border);
    border-radius: 8px;
  }
  .preview-notice {
    display: flex;
    align-items: center;
    gap: 4px 8px;
    flex-wrap: wrap;
    min-width: 0;
    line-height: 1.4;
  }
  .preview-notice span {
    color: var(--primary);
    font-weight: 600;
  }
  .preview-notice bdi {
    font-variant-numeric: tabular-nums;
  }
  :is(a, button):focus-visible,
  .preview-actions :global(select):focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
  @container preview-page (max-width: 740px) {
    .preview-notice {
      order: 1;
    }
    .preview-actions {
      gap: 8px;
    }
  }
  @container preview-page (max-width: 580px) {
    .preview-title {
      display: none;
    }
    .preview-navigation.embedded {
      grid-template-columns: minmax(0, 1fr) auto;
    }
    .preview-navigation {
      display: grid;
      grid-template-columns: auto minmax(0, 1fr) auto;
      gap: 3px;
      margin-bottom: 3px;
    }
    .preview-actions {
      gap: 2px;
    }
    .preview-navigation a span,
    .preview-actions button span {
      display: none;
    }
    .preview-actions button,
    .preview-navigation a {
      justify-content: center;
      min-width: 36px;
    }
    .preview-navigation a {
      justify-self: start;
    }
    .preview-notice {
      order: 0;
      gap: 0 4px;
      overflow-wrap: anywhere;
    }
    .preview-notice span {
      flex-basis: 100%;
    }
  }
  @media (min-width: 40rem) and (max-height: 48rem) {
    .creation-preview-page {
      padding-block: 6px;
    }
    .preview-navigation {
      margin-bottom: 4px;
    }
  }
  @media (max-width: 540px) {
    .creation-preview-page {
      padding-block: 8px;
    }
  }
  @container preview-page (max-width: 330px) {
    .preview-navigation {
      grid-template-columns: 1fr auto;
    }
    .preview-notice {
      grid-column: 1 / -1;
      order: 1;
    }
    .preview-notice span {
      flex-basis: auto;
    }
  }
</style>
