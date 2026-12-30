<script lang="ts">
  import { ArrowUpRight, Check, Layers, RefreshCw } from "@lucide/svelte";
  import {
    existingHomeAssistantHref,
    installationMark,
  } from "#lib/adoption/existing-home-assistant.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { DetectedExistingApp } from "#lib/api/unifier.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { isSmartHomeApp } from "#lib/wizard/existing-apps.js";

  let {
    apps,
    smartHomeOrigin,
    onAdopt,
    onOverride,
    compact = false,
  }: {
    apps: DetectedExistingApp[];
    /** Current Smart Home instance-origin setting ("existing" | "new" | undefined). */
    smartHomeOrigin?: string | boolean;
    onAdopt?: (app: DetectedExistingApp) => void;
    onOverride?: (app: DetectedExistingApp) => void;
    compact?: boolean;
  } = $props();

  const creation = useCreationContext();

  const firstClassApps = $derived(
    apps.filter((app) => app.spectrum_tier === "first_class"),
  );
  const smartHomeApps = $derived(firstClassApps.filter(isSmartHomeApp));
  const multipleSmartHome = $derived(smartHomeApps.length > 1);
  const adoptingExistingGlobal = $derived(smartHomeOrigin === "existing");
  const settingUpNewGlobal = $derived(smartHomeOrigin === "new");

  function appIcon(app: DetectedExistingApp): string | undefined {
    return app.logo?.url || app.icon_url || undefined;
  }

  function appDocs(app: DetectedExistingApp): string | undefined {
    return app.docs_url || app.homepage_url || undefined;
  }

  function nonSmartHomeNote(app: DetectedExistingApp): string | undefined {
    if (app.adoption_mode === "stack_it") {
      return tr("wizard.existingApps.stackItNote");
    }
    if (app.adoption_mode === "unsupported") {
      return tr(
        app.adoption_reason_code === "application_part_of_known"
          ? "ui.services.adoptionPartOfKnown"
          : "ui.services.adoptionProfileMissing",
      );
    }
    return undefined;
  }
</script>

{#if firstClassApps.length > 0}
  <section
    class="rounded-xl border border-primary/30 bg-primary/5 text-sm space-y-3 {compact
      ? 'p-3'
      : 'p-4'}"
    aria-label={tr("wizard.existingApps.title")}
    data-testid="existing-app-takeover-banner"
  >
    <div class="flex items-start gap-2.5">
      <Layers
        size={18}
        class="mt-0.5 shrink-0 text-primary"
        aria-hidden="true"
      />
      <div class="min-w-0 space-y-0.5">
        <p class="font-medium text-foreground">
          {tr("wizard.existingApps.title")}
        </p>
        {#if !compact}
          <p class="text-xs text-muted-foreground">
            {tr("wizard.existingApps.subtitle")}
          </p>
        {/if}
      </div>
    </div>

    <ul class="space-y-2.5">
      {#each firstClassApps as app (`${app.service_id || ""}:${app.source?.server_id || ""}:${app.source?.ref || app.app_id}:${app.compose_project || ""}:${app.container_id || ""}`)}
        {@const icon = appIcon(app)}
        {@const docs = appDocs(app)}
        {@const smartHome = isSmartHomeApp(app)}
        {@const mark = installationMark(app, firstClassApps)}
        {@const note = smartHome ? undefined : nonSmartHomeNote(app)}
        {@const adoptingExisting =
          smartHome && !multipleSmartHome && smartHomeOrigin === "existing"}
        {@const settingUpNew =
          smartHome && !multipleSmartHome && smartHomeOrigin === "new"}
        {@const reviewHref = smartHome
          ? existingHomeAssistantHref({
              installation: app.source?.ref || undefined,
              server: app.source?.server_id || undefined,
              ...creation.existingHomeAssistant,
              answer:
                compact && smartHomeOrigin !== "new" ? "existing" : undefined,
            })
          : undefined}
        <li
          class="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-border bg-card/80 px-3 py-2.5"
          data-testid={`detected-existing-app-${app.app_id}`}
        >
          <div class="flex min-w-0 items-center gap-3">
            {#if icon}
              <img
                src={icon}
                alt=""
                class="h-8 w-8 shrink-0 rounded-md object-contain"
                loading="lazy"
              />
            {:else}
              <span
                class="grid h-8 w-8 shrink-0 place-items-center rounded-md bg-muted text-xs font-semibold uppercase text-muted-foreground"
                aria-hidden="true"
              >
                {app.display_name.slice(0, 2)}
              </span>
            {/if}
            <div class="min-w-0">
              <div class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                <strong class="font-medium text-foreground">
                  {app.display_name}
                </strong>
                {#if mark}<bdi
                    class="text-xs [overflow-wrap:anywhere]"
                    data-testid="installation-mark">{mark}</bdi
                  >{/if}
                {#if app.source?.version}
                  <span class="text-xs text-muted-foreground">
                    <bdi>{app.source.version}</bdi>
                  </span>
                {/if}
                {#if app.vendor_name}
                  <span class="text-xs text-muted-foreground">
                    {tr("wizard.existingApps.byVendor", {
                      vendor: app.vendor_name,
                    })}
                  </span>
                {/if}
                {#if docs}
                  <a
                    href={docs}
                    target="_blank"
                    rel="noreferrer"
                    class="inline-flex items-center gap-0.5 text-xs text-primary hover:underline"
                  >
                    {tr("wizard.existingApps.docs")}
                    <ArrowUpRight size={12} aria-hidden="true" />
                  </a>
                {/if}
              </div>
              {#if note}
                <p class="text-xs text-muted-foreground">
                  {note}
                </p>
              {/if}
            </div>
          </div>

          {#if smartHome}
            <div class="flex flex-wrap items-center gap-2">
              {#if reviewHref}
                <a
                  href={reviewHref}
                  class="inline-flex items-center gap-1 rounded-md border border-primary/50 bg-background px-2.5 py-1 text-xs font-medium text-primary transition-colors hover:border-primary hover:bg-primary/5"
                  data-testid="existing-home-assistant-link"
                >
                  {tr("wizard.existingApps.viewHomeAssistant")}
                  <ArrowUpRight size={12} aria-hidden="true" />
                </a>
              {/if}
              {#if !multipleSmartHome && (onAdopt || onOverride)}
                <button
                  type="button"
                  class="inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-xs font-medium transition-colors {adoptingExisting
                    ? 'border-primary bg-primary text-primary-foreground'
                    : 'border-border bg-background text-foreground hover:border-primary'}"
                  aria-pressed={adoptingExisting}
                  data-testid="existing-app-adopt-btn"
                  onclick={() => onAdopt?.(app)}
                >
                  {#if adoptingExisting}
                    <Check size={13} aria-hidden="true" />
                    {tr("wizard.existingApps.adopted")}
                  {:else}
                    {tr("ui.existingHomeAssistant.choice.existing")}
                  {/if}
                </button>
                <button
                  type="button"
                  class="inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-xs font-medium transition-colors {settingUpNew
                    ? 'border-primary bg-primary/10 text-primary'
                    : 'border-border bg-background text-muted-foreground hover:text-foreground'}"
                  aria-pressed={settingUpNew}
                  data-testid="existing-app-override-btn"
                  onclick={() => onOverride?.(app)}
                >
                  <RefreshCw size={12} aria-hidden="true" />
                  {settingUpNew
                    ? tr("wizard.existingApps.freshSelected")
                    : tr("wizard.existingApps.installFresh")}
                </button>
              {/if}
            </div>
          {/if}
        </li>
      {/each}
    </ul>
    {#if multipleSmartHome && (onAdopt || onOverride)}
      <div
        class="flex flex-wrap items-center gap-2 pt-1"
        data-testid="existing-app-shared-decision"
      >
        <button
          type="button"
          class="inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-xs font-medium transition-colors {adoptingExistingGlobal
            ? 'border-primary bg-primary text-primary-foreground'
            : 'border-border bg-background text-foreground hover:border-primary'}"
          aria-pressed={adoptingExistingGlobal}
          data-testid="existing-app-adopt-btn"
          onclick={() => {
            const first = smartHomeApps[0];
            if (first) onAdopt?.(first);
          }}
        >
          {#if adoptingExistingGlobal}
            <Check size={13} aria-hidden="true" />
            {tr("wizard.existingApps.adopted")}
          {:else}
            {tr("ui.existingHomeAssistant.choice.existing")}
          {/if}
        </button>
        <button
          type="button"
          class="inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-xs font-medium transition-colors {settingUpNewGlobal
            ? 'border-primary bg-primary/10 text-primary'
            : 'border-border bg-background text-muted-foreground hover:text-foreground'}"
          aria-pressed={settingUpNewGlobal}
          data-testid="existing-app-override-btn"
          onclick={() => {
            const first = smartHomeApps[0];
            if (first) onOverride?.(first);
          }}
        >
          <RefreshCw size={12} aria-hidden="true" />
          {settingUpNewGlobal
            ? tr("wizard.existingApps.freshSelected")
            : tr("wizard.existingApps.installFresh")}
        </button>
      </div>
    {/if}
  </section>
{/if}
