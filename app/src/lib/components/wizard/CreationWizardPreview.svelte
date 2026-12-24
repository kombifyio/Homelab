<script lang="ts">
  import { ArrowLeft, RotateCcw } from "@lucide/svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import LanguageSwitcher from "#lib/components/ui/LanguageSwitcher.svelte";
  import {
    createDefaultConfig,
    CANONICAL_USE_CASE_GOALS,
  } from "#lib/wizard/index.js";
  import {
    loadPreviewUseCaseCatalog,
    type UseCaseCatalogView,
  } from "#lib/api/useCaseCatalog.js";
  import CreationGoals from "./CreationGoals.svelte";
  import CloudDataConsent from "./CloudDataConsent.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import ThemeToggle from "../ui/ThemeToggle.svelte";
  import PlatformStep from "./steps/PlatformStep.svelte";
  import type { PlatformService } from "#lib/api/useCaseCatalog.js";
  import ServerStep from "./steps/ServerStep.svelte";
  import OwnerReadiness from "./owner/OwnerReadiness.svelte";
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
  // Sandbox sample of a Modern Homelab distribution that puts an app with
  // its data on the cloud server; no recommendation is requested.
  let lookConsent = $state<Record<string, boolean>>({});
  provideCreationContext(appCreationContext());
  // The tiles of exactly one StackKits release: the repin renders the same
  // response the runtime API serves into static/preview-catalogs/<tag>.json.
  let catalog = $state(new Map<string, UseCaseCatalogView>());
  let platform = $state<PlatformService[]>([]);
  let releaseTag = $state<string | undefined>(undefined);
  $effect(() => {
    const tag = catalogTag;
    let cancelled = false;
    void loadPreviewUseCaseCatalog(tag).then((loaded) => {
      if (cancelled) return;
      catalog = loaded.views;
      platform = loaded.platform ?? [];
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
  let previewStep = $state<"goals" | "configure" | "node" | "platform" | "household">(
    "goals",
  );
</script>

<div class="creation-preview-page">
  <nav class="preview-navigation" aria-label={tr("wizard.preview.navigation")}>
    <a href={NEW_SERVER_CREATION_HREF}
      ><ArrowLeft size={15} aria-hidden="true" />{tr("wizard.preview.back")}</a
    >
    <div class="preview-actions">
      <ThemeToggle />
      <button
        type="button"
        onclick={() => {
          config = initialConfig();
        }}
        ><RotateCcw size={14} aria-hidden="true" />{tr(
          "wizard.preview.reset",
        )}</button
      >
      <LanguageSwitcher label={tr("wizard.preview.language")} />
    </div>
  </nav>
  <aside class="preview-notice" role="note" data-testid="preview-release">
    {tr("wizard.preview.sandboxNotice")}{#if releaseTag}
      · {tr("wizard.preview.release", { tag: releaseTag })}{/if}
  </aside>
  <div
    class="preview-steps"
    role="group"
    aria-label={tr("wizard.preview.navigation")}
  >
    <button
      type="button"
      aria-pressed={previewStep === "goals"}
      onclick={() => (previewStep = "goals")}
      >{tr("wizard.server.preview.goals")}</button
    >
    <button
      type="button"
      aria-pressed={previewStep === "configure"}
      onclick={() => (previewStep = "configure")}
      >{tr("wizard.goals.configure.tab")}</button
    >
    <button
      type="button"
      aria-pressed={previewStep === "node"}
      onclick={() => (previewStep = "node")}
      >{tr("wizard.server.preview.node")}</button
    >
    {#if platform.length}
      <button
        data-testid="platform-step"
        type="button"
        aria-pressed={previewStep === "platform"}
        onclick={() => (previewStep = "platform")}
        >{tr("wizard.platform.title")}</button
      >
    {/if}
    <button
      type="button"
      data-testid="preview-household"
      aria-pressed={previewStep === "household"}
      onclick={() => (previewStep = "household")}
      >{tr("wizard.identity.people")}</button
    >
  </div>
  {#if previewStep === "household"}
    {#key config}
      <OwnerReadiness
        preview
        owner={{
          status: "active",
          recovery_ready: true,
          owner_device_ready: false,
          remote_reach: "off",
          hub_url: "https://base.example.test/device/",
          companion_link: "https://kombify.io/app/homelab/enroll#address=https%3A%2F%2Fbase.example.test%23okf%3DAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
          owner_key_fingerprint: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
        }}
      />
      <HouseholdAppPicker name="Alex" current={["files"]} />
    {/key}
  {:else if previewStep === "platform"}
    <PlatformStep bind:config services={platform} managedAddress />
  {:else if previewStep === "node"}
    <ServerStep bind:config reviewMode={true} />
  {:else}
    <CreationGoals
      bind:config
      {catalog}
      stage={previewStep === "configure" ? "configure" : "pick"}
      onstagechange={(stage) =>
        (previewStep = stage === "configure" ? "configure" : "goals")}
      reviewMode={true}
      onGoalChange={(goal, value) => {
        if (config.goals) config.goals[goal] = value;
      }}
      onSettingChange={(goal, setting, value) => {
        config.useCaseSettings ??= {};
        config.useCaseSettings[goal] = {
          ...config.useCaseSettings[goal],
          [setting]: value,
        };
      }}
    />
    {#if look === "cloud-data" || look === "cloud-data-home-unfit"}
      <div class="preview-cloud-data">
        <CloudDataConsent
          placements={[
            { key: "dev", placement: "dev", workload: "dev", goal: "dev", app: "Forgejo", server: "Cloud VPS" },
            { key: "wiki", placement: "wiki", workload: "wiki", goal: "wiki", app: "DokuWiki", server: "Cloud VPS" },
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
    padding: clamp(20px, 3vw, 32px);
    padding-top: 24px;
    width: 100%;
    min-width: 0;
  }
  .preview-navigation,
  .preview-actions {
    display: flex;
    align-items: center;
    gap: 16px;
  }
  .preview-steps {
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
    max-width: 100%;
    margin-block: 18px 24px;
    padding: 4px;
    border: 1px solid var(--border);
    border-radius: var(--radius-control, 10px);
    width: fit-content;
  }
  .preview-steps button {
    padding: 7px 14px;
    font-size: 12px;
    color: var(--muted-foreground);
    border-radius: calc(var(--radius-control, 10px) - 4px);
  }
  .preview-steps button[aria-pressed="true"] {
    background: var(--muted);
    color: var(--foreground);
  }
  .preview-navigation {
    justify-content: space-between;
    flex-wrap: wrap;
    margin-bottom: 18px;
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
  .preview-actions :global(select) {
    padding: 7px;
    color: var(--foreground);
    background: var(--card);
    border: 1px solid var(--border);
    border-radius: 8px;
  }
  .preview-notice {
    padding: 12px 16px;
    margin-bottom: 28px;
    border-inline-start: 2px solid var(--primary);
    background: var(--muted);
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.7;
  }
  :is(a, button):focus-visible,
  .preview-actions :global(select):focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 4px;
  }
  @media (max-width: 520px) {
    .preview-navigation {
      align-items: flex-start;
    }
    .preview-actions {
      gap: 8px;
    }
  }
</style>
