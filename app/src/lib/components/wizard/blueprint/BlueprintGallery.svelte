<script lang="ts">
  import { onDestroy } from "svelte";
  import {
    ArrowLeftRight,
    Download,
    FileCheck2,
    GitFork,
    Layers,
    OctagonX,
    Search,
    ShieldAlert,
    ShieldCheck,
    Upload,
  } from "@lucide/svelte";
  import { Toggle } from "@kombiverselabs/ui/primitives";
  import {
    BlueprintRefused,
    InvalidBlueprintFile,
    forkBlueprint,
    previewBlueprint,
    type BlueprintForkResult,
    type BlueprintGalleryView,
    type BlueprintSource,
    type BlueprintTarget,
  } from "#lib/api/blueprint.js";
  import {
    list,
    type BlueprintBinding,
    type BlueprintGalleryEntry,
    type BlueprintRepair,
    type BlueprintReport,
  } from "#lib/api/blueprintReport.js";
  import type { BlueprintProfile } from "#lib/api/useCaseCatalog.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { repairedBinding, setupLimit } from "#lib/wizard/blueprintRepairs.js";
  import { creationTemplates } from "#lib/wizard/creationTemplates.js";
  import {
    WORKLOAD_BOOTSTRAP_LEVELS,
    type WorkloadBootstrapLevel,
  } from "#lib/wizard/types.js";
  import Report from "./BlueprintReport.svelte";
  import {
    allowedForkLicenses,
    comparableFromEntry,
    comparableFromProfile,
    compareGalleryVersions,
    filterGalleryEntries,
    handoffConfigFromReport,
    type ApprovedBlueprintHandoff,
    type GalleryComparableItem,
    type GalleryLicense,
  } from "./gallery-model.js";
  import { appName, levelName } from "./names.js";

  export interface GalleryTargetOption {
    id: string;
    label: string;
    target: BlueprintTarget;
  }

  let {
    gallery,
    targets = [],
    initialReport,
    initialSourceLabel,
    onhandoff,
    onpreview,
  }: {
    gallery: BlueprintGalleryView;
    targets?: GalleryTargetOption[];
    initialReport?: BlueprintReport;
    initialSourceLabel?: string;
    onhandoff?: (handoff: ApprovedBlueprintHandoff) => void | Promise<void>;
    /** Optional preview handler override for offline sandbox demonstrations. */
    onpreview?: (
      target: BlueprintTarget,
      source: BlueprintSource,
      binding: BlueprintBinding | undefined,
      signal: AbortSignal,
    ) => Promise<BlueprintReport>;
  } = $props();

  const uid = $props.id();
  let query = $state("");
  let statusFilter = $state<"all" | "listed" | "unavailable">("all");
  let selectedTargetId = $state("");
  let setupLevel = $state<WorkloadBootstrapLevel>("identity");
  let extrasByProfile = $state<Record<string, string[]>>({});
  let privateFile = $state.raw<File>();
  let publicationFiles = $state<Record<string, File>>({});

  let activeSource = $state.raw<BlueprintSource>();
  let activeSourceLabel = $state("");
  let report = $state.raw<BlueprintReport>();
  let untouchedFile = $state(false);
  let busy = $state(false);
  let problem = $state<MessageKey>();
  let request: AbortController | undefined;

  // Version comparison (up to 2 comparable items)
  let compareKeys = $state<string[]>([]);

  // Data-only fork preparation drawer
  let forkTarget = $state<{
    source?: BlueprintSource;
    sourceLabel: string;
    parentDigest?: string;
    parentLicense?: string;
    suggestedId: string;
  } | null>(null);
  let forkPublisher = $state("");
  let forkId = $state("");
  let forkVersion = $state("1.0.0");
  let forkLicense = $state<GalleryLicense>("CC-BY-4.0");
  let forkBusy = $state(false);
  let forkError = $state<MessageKey>();
  let forkResult = $state.raw<BlueprintForkResult>();

  $effect(() => {
    if (!selectedTargetId && targets.length > 0) {
      selectedTargetId = targets[0]!.id;
    }
  });

  $effect(() => {
    if (initialReport && !report) {
      report = initialReport;
      activeSourceLabel = initialSourceLabel ?? "";
    }
  });

  onDestroy(() => request?.abort());

  const currentTarget = $derived(
    targets.find((item) => item.id === selectedTargetId) ?? targets[0],
  );

  const filteredProfiles = $derived.by(() => {
    const needle = query.trim().toLowerCase();
    if (!needle) return gallery.profiles;
    return gallery.profiles.filter((profile) => {
      const title = profileTitle(profile.id).toLowerCase();
      const goals = (profile.blueprintGoals ?? profile.goals ?? [])
        .join(" ")
        .toLowerCase();
      return (
        profile.id.toLowerCase().includes(needle) ||
        title.includes(needle) ||
        goals.includes(needle)
      );
    });
  });

  const filteredEntries = $derived(
    filterGalleryEntries(gallery.entries, query, statusFilter),
  );

  const allComparables = $derived.by(() => {
    const items: GalleryComparableItem[] = [];
    for (const profile of gallery.profiles) {
      items.push(comparableFromProfile(profile, gallery.cli_version ?? ""));
    }
    for (const entry of gallery.entries) {
      items.push(comparableFromEntry(entry));
    }
    return items;
  });

  const comparedPair = $derived.by(() => {
    if (compareKeys.length !== 2) return null;
    const left = allComparables.find((item) => item.key === compareKeys[0]);
    const right = allComparables.find((item) => item.key === compareKeys[1]);
    if (!left || !right) return null;
    return { left, right, diff: compareGalleryVersions(left, right) };
  });

  const limit = $derived(
    report && untouchedFile ? setupLimit(report, setupLevel) : undefined,
  );

  const pubStatusKeys: Record<string, MessageKey> = {
    listed: "wizard.blueprint.status.listed",
    revoked: "wizard.blueprint.status.revoked",
    withdrawn: "wizard.blueprint.status.withdrawn",
    stale: "wizard.blueprint.status.stale",
  };

  function profileTitle(id: string): string {
    const template = creationTemplates(gallery.profiles).find(
      (item) => item.id === id,
    );
    return template ? tr(template.titleKey) : id;
  }

  function profileExtras(id: string): string[] {
    return extrasByProfile[id] ?? [];
  }

  function toggleExtra(profileId: string, ref: string, enabled: boolean) {
    const current = profileExtras(profileId);
    const next = enabled
      ? current.includes(ref)
        ? current
        : [...current, ref]
      : current.filter((item) => item !== ref);
    extrasByProfile = { ...extrasByProfile, [profileId]: next };
  }

  function toggleCompare(key: string) {
    if (compareKeys.includes(key)) {
      compareKeys = compareKeys.filter((item) => item !== key);
      return;
    }
    compareKeys =
      compareKeys.length >= 2 ? [compareKeys[1]!, key] : [...compareKeys, key];
  }

  async function inspect(
    source: BlueprintSource,
    label: string,
    repair?: BlueprintRepair | "limit",
  ) {
    if (busy || !currentTarget) return;
    request?.abort();
    const controller = new AbortController();
    request = controller;
    activeSource = source;
    activeSourceLabel = label;
    problem = undefined;
    busy = true;
    try {
      let binding: BlueprintBinding | undefined;
      if (repair === "limit") {
        if (!limit || !("file" in source)) return;
        binding = limit.binding;
      } else if (repair && report) {
        binding = repairedBinding(report, repair);
      }
      const runner = onpreview ?? previewBlueprint;
      const next = await runner(
        currentTarget.target,
        source,
        binding,
        controller.signal,
      );
      if (request === controller) {
        report = next;
        untouchedFile = !repair && "file" in source;
      }
    } catch (error) {
      if (request !== controller) return;
      if (!repair) report = undefined;
      if (error instanceof InvalidBlueprintFile)
        problem = "wizard.blueprint.pick.fileError";
      else if (error instanceof BlueprintRefused)
        problem = "wizard.blueprint.pick.refused";
      else
        problem = repair
          ? "wizard.blueprint.pick.retry"
          : "wizard.blueprint.pick.error";
    } finally {
      if (request === controller) {
        busy = false;
        request = undefined;
      }
    }
  }

  async function inspectProfile(profile: BlueprintProfile) {
    await inspect(
      {
        profile: {
          id: profile.id,
          setupLevel,
          with: [...profileExtras(profile.id)],
        },
      },
      `${profileTitle(profile.id)} (${gallery.cli_version || "release"})`,
    );
  }

  async function inspectPublication(entry: BlueprintGalleryEntry) {
    const file = publicationFiles[entry.digest];
    if (!file) return;
    const pub = entry.publication;
    await inspect(
      { file, publicationDigest: entry.digest },
      `${pub.publisher}/${pub.id}@${pub.version}`,
    );
  }

  async function inspectPrivateFile() {
    if (!privateFile) return;
    await inspect({ file: privateFile }, privateFile.name);
  }

  async function handleRepair(repair: BlueprintRepair | "limit") {
    if (!activeSource) return;
    await inspect(activeSource, activeSourceLabel, repair);
  }

  function openForkForProfile(profile: BlueprintProfile) {
    forkResult = undefined;
    forkError = undefined;
    forkPublisher = "";
    forkId = `${profile.id}-custom`;
    forkVersion = "1.0.0";
    forkLicense = "CC-BY-4.0";
    forkTarget = {
      source: {
        profile: {
          id: profile.id,
          setupLevel,
          with: [...profileExtras(profile.id)],
        },
      },
      sourceLabel: profileTitle(profile.id),
      suggestedId: `${profile.id}-custom`,
    };
  }

  function openForkForPublication(entry: BlueprintGalleryEntry) {
    if (entry.status !== "listed") return;
    const pub = entry.publication;
    const allowed = allowedForkLicenses(pub.license);
    forkResult = undefined;
    forkError = undefined;
    forkPublisher = "";
    forkId = `${pub.id}-fork`;
    forkVersion = "1.0.0";
    forkLicense = allowed[0] ?? "CC-BY-4.0";
    const file = publicationFiles[entry.digest];
    forkTarget = {
      source: file ? { file } : undefined,
      sourceLabel: `${pub.publisher}/${pub.id}@${pub.version}`,
      parentDigest: entry.digest,
      parentLicense: pub.license,
      suggestedId: `${pub.id}-fork`,
    };
  }

  async function submitFork(event: SubmitEvent) {
    event.preventDefault();
    if (!forkTarget?.source || forkBusy) return;
    forkBusy = true;
    forkError = undefined;
    forkResult = undefined;
    try {
      forkResult = await forkBlueprint({
        source: forkTarget.source,
        publisher: forkPublisher,
        id: forkId,
        version: forkVersion,
        license: forkLicense,
        forkOf: forkTarget.parentDigest,
      });
    } catch {
      forkError = "wizard.blueprint.gallery.forkError";
    } finally {
      forkBusy = false;
    }
  }

  function downloadJson(name: string, value: Record<string, unknown>) {
    const blob = new Blob([JSON.stringify(value, null, 2) + "\n"], {
      type: "application/json",
    });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = name;
    anchor.click();
    URL.revokeObjectURL(url);
  }

  async function handleApply(approved: BlueprintReport) {
    if (!onhandoff) return;
    const handoff = handoffConfigFromReport(approved, activeSourceLabel);
    if (!handoff) return;
    await onhandoff(handoff);
  }
</script>

<div class="gallery" data-testid="blueprint-gallery">
  <section class="controls" aria-label={tr("wizard.blueprint.gallery.title")}>
    <div class="control-row">
      <div class="field grow">
        <label for="{uid}-target"
          >{tr("wizard.blueprint.gallery.targetLabel")}</label
        >
        {#if targets.length > 0}
          <select
            id="{uid}-target"
            class="input"
            bind:value={selectedTargetId}
            data-testid="gallery-target-select"
          >
            {#each targets as item (item.id)}
              <option value={item.id}>{item.label}</option>
            {/each}
          </select>
        {:else}
          <p class="note">{tr("wizard.blueprint.gallery.targetNone")}</p>
        {/if}
      </div>
      <div class="field">
        <label for="{uid}-level"
          >{tr("wizard.blueprint.gallery.setupLevel")}</label
        >
        <select
          id="{uid}-level"
          class="input"
          bind:value={setupLevel}
          data-testid="gallery-level-select"
        >
          {#each WORKLOAD_BOOTSTRAP_LEVELS as value (value)}
            <option {value}>{levelName(value)}</option>
          {/each}
        </select>
      </div>
    </div>
    <p class="note privacy-note">
      <ShieldCheck size={14} aria-hidden="true" />
      <span>{tr("wizard.blueprint.gallery.targetNote")}</span>
    </p>
    <div class="search-row">
      <label class="search-box">
        <Search size={15} aria-hidden="true" />
        <input
          type="search"
          class="search-input"
          bind:value={query}
          placeholder={tr("wizard.blueprint.gallery.searchPlaceholder")}
          data-testid="gallery-search"
        />
      </label>
      <div class="filter-pills" role="group" aria-label={tr("wizard.blueprint.provenance.trust")}>
        {#each ["all", "listed", "unavailable"] as const as filter (filter)}
          <button
            type="button"
            class="pill"
            aria-pressed={statusFilter === filter}
            onclick={() => (statusFilter = filter)}
          >
            {tr(
              filter === "all"
                ? "wizard.blueprint.gallery.filterAll"
                : filter === "listed"
                  ? "wizard.blueprint.gallery.filterListed"
                  : "wizard.blueprint.gallery.filterUnavailable",
            )}
          </button>
        {/each}
      </div>
    </div>
  </section>

  {#if gallery.affected_home}
    <div class="notice warning" role="status" data-testid="gallery-affected-home">
      <ShieldAlert size={16} aria-hidden="true" />
      <span>
        {tr("wizard.blueprint.gallery.affectedWarning", {
          status: gallery.affected_home.status,
        })}
      </span>
    </div>
  {/if}

  {#if !gallery.available}
    <div class="notice info" role="status" data-testid="gallery-unavailable">
      <ShieldAlert size={16} aria-hidden="true" />
      <div>
        <strong>{tr("wizard.blueprint.gallery.unavailableTitle")}</strong>
        <p class="note">{tr("wizard.blueprint.gallery.unavailableBody")}</p>
      </div>
    </div>
  {/if}

  {#if comparedPair}
    <section class="panel compare" data-testid="gallery-compare-panel">
      <header class="panel-head">
        <h3>
          <ArrowLeftRight size={16} aria-hidden="true" />
          {tr("wizard.blueprint.gallery.compareTitle")}
        </h3>
        <Button
          size="sm"
          variant="secondary"
          onclick={() => (compareKeys = [])}
        >
          {tr("wizard.blueprint.gallery.compareClear")}
        </Button>
      </header>
      <div class="compare-grid">
        <div class="compare-col">
          <strong>{comparedPair.left.title}</strong>
          <p class="note">
            {comparedPair.left.publisher} · v{comparedPair.left.version} · {comparedPair.left.license}
          </p>
          <span class="trust-pill" data-trust={comparedPair.left.status}>
            {tr(pubStatusKeys[comparedPair.left.status] ?? "wizard.blueprint.unknown")}
          </span>
        </div>
        <div class="compare-col">
          <strong>{comparedPair.right.title}</strong>
          <p class="note">
            {comparedPair.right.publisher} · v{comparedPair.right.version} · {comparedPair.right.license}
          </p>
          <span class="trust-pill" data-trust={comparedPair.right.status}>
            {tr(pubStatusKeys[comparedPair.right.status] ?? "wizard.blueprint.unknown")}
          </span>
        </div>
      </div>
      <div class="compare-facts">
        {#if comparedPair.diff.lineageRelated}
          <span class="chip">{tr("wizard.blueprint.gallery.compareLineage")}</span>
        {/if}
        {#if comparedPair.left.blueprintDigest && comparedPair.right.blueprintDigest}
          <span class="chip">
            {tr(
              comparedPair.diff.sameContent
                ? "wizard.blueprint.gallery.compareSameContent"
                : "wizard.blueprint.gallery.compareDifferentContent",
            )}
          </span>
        {/if}
        {#if comparedPair.diff.sharedGoals.length > 0}
          <p class="note">
            <strong>{tr("wizard.blueprint.gallery.compareShared")}:</strong>
            {comparedPair.diff.sharedGoals.map((g) => appName(g, g)).join(", ")}
          </p>
        {/if}
        {#if comparedPair.diff.addedGoals.length > 0}
          <p class="note">
            <strong>{tr("wizard.blueprint.gallery.compareAdded")}:</strong>
            {comparedPair.diff.addedGoals.map((g) => appName(g, g)).join(", ")}
          </p>
        {/if}
        {#if comparedPair.diff.removedGoals.length > 0}
          <p class="note">
            <strong>{tr("wizard.blueprint.gallery.compareRemoved")}:</strong>
            {comparedPair.diff.removedGoals.map((g) => appName(g, g)).join(", ")}
          </p>
        {/if}
      </div>
    </section>
  {/if}

  {#if filteredProfiles.length > 0}
    <section class="section" aria-labelledby="{uid}-official">
      <h2 id="{uid}-official">
        <Layers size={16} aria-hidden="true" />
        {tr("wizard.blueprint.gallery.officialSection")}
      </h2>
      <div class="card-grid">
        {#each filteredProfiles as profile (profile.id)}
          {@const key = `profile:${profile.id}`}
          {@const comparing = compareKeys.includes(key)}
          <article class="card" data-testid={`gallery-profile-${profile.id}`}>
            <header class="card-head">
              <div>
                <h3>{profileTitle(profile.id)}</h3>
                <p class="meta">
                  kombify/{profile.id} · v{gallery.cli_version || "release"} · Apache-2.0
                </p>
              </div>
              <span class="trust-pill" data-trust="listed">
                {tr("wizard.blueprint.status.listed")}
              </span>
            </header>
            <p class="apps">
              <strong>{tr("wizard.blueprint.gallery.combinations")}:</strong>
              {(profile.blueprintGoals ?? profile.goals ?? [])
                .map((goal) => appName(goal, goal))
                .join(" · ")}
            </p>
            {#if profile.optionalWorkloads?.length}
              <fieldset class="extras">
                <legend class="note">{tr("wizard.blueprint.gallery.extras")}</legend>
                <div class="extra-list">
                  {#each profile.optionalWorkloads as ref (ref)}
                    <Toggle
                      pressed={profileExtras(profile.id).includes(ref)}
                      label={appName(ref)}
                      onchange={(enabled) => toggleExtra(profile.id, ref, enabled)}
                    >
                      {appName(ref)}
                    </Toggle>
                  {/each}
                </div>
              </fieldset>
            {/if}
            <div class="card-actions">
              <Button
                size="sm"
                variant="primary"
                disabled={busy || !currentTarget}
                testId={`gallery-inspect-${profile.id}`}
                onclick={() => void inspectProfile(profile)}
              >
                <FileCheck2 size={14} aria-hidden="true" />
                {tr("wizard.blueprint.gallery.inspect")}
              </Button>
              <Button
                size="sm"
                variant="secondary"
                onclick={() => toggleCompare(key)}
              >
                <ArrowLeftRight size={14} aria-hidden="true" />
                {comparing
                  ? tr("wizard.blueprint.gallery.comparing")
                  : tr("wizard.blueprint.gallery.compare")}
              </Button>
              <Button
                size="sm"
                variant="secondary"
                onclick={() => openForkForProfile(profile)}
              >
                <GitFork size={14} aria-hidden="true" />
                {tr("wizard.blueprint.gallery.fork")}
              </Button>
            </div>
          </article>
        {/each}
      </div>
    </section>
  {/if}

  {#if gallery.available && filteredEntries.length > 0}
    <section class="section" aria-labelledby="{uid}-community">
      <div class="section-head">
        <h2 id="{uid}-community">
          <GitFork size={16} aria-hidden="true" />
          {tr("wizard.blueprint.gallery.communitySection")}
        </h2>
        {#if gallery.trust}
          <span class="note">
            {tr("wizard.blueprint.provenance.indexMeta", {
              sequence: String(gallery.trust.sequence),
              expires: gallery.trust.expiresAt.slice(0, 10),
            })}
          </span>
        {/if}
      </div>
      <div class="card-grid">
        {#each filteredEntries as entry (entry.digest)}
          {@const pub = entry.publication}
          {@const ancestors = list(entry.ancestors)}
          {@const key = `pub:${entry.digest}`}
          {@const comparing = compareKeys.includes(key)}
          {@const blocked = entry.status !== "listed"}
          <article
            class="card"
            data-trust={entry.status}
            data-testid={`gallery-entry-${pub.publisher}-${pub.id}-${pub.version}`}
          >
            <header class="card-head">
              <div>
                <h3>{pub.publisher}/{pub.id}</h3>
                <p class="meta">
                  v{pub.version} · {pub.license}
                </p>
              </div>
              <span class="trust-pill" data-trust={entry.status}>
                {tr(pubStatusKeys[entry.status] ?? "wizard.blueprint.unknown")}
              </span>
            </header>
            {#if ancestors.length > 0}
              <p class="lineage">
                <GitFork size={13} aria-hidden="true" />
                <span>{tr("wizard.blueprint.provenance.lineage")}:</span>
                {ancestors
                  .map(
                    (ancestor) =>
                      `${ancestor.publisher}/${ancestor.id}@${ancestor.version} (${ancestor.license})`,
                  )
                  .join(" ← ")}
              </p>
            {/if}
            {#if !blocked}
              <label class="file-attach">
                <span class="note">{tr("wizard.blueprint.gallery.attachFile")}</span>
                <input
                  type="file"
                  accept=".json,application/json"
                  onchange={(event) => {
                    const chosen = event.currentTarget.files?.[0];
                    if (chosen) {
                      publicationFiles = {
                        ...publicationFiles,
                        [entry.digest]: chosen,
                      };
                    }
                  }}
                />
              </label>
            {/if}
            <div class="card-actions">
              {#if blocked}
                <span class="blocked-tag">
                  <OctagonX size={14} aria-hidden="true" />
                  {tr("wizard.blueprint.gallery.blockedAction", {
                    status: tr(pubStatusKeys[entry.status] ?? "wizard.blueprint.unknown"),
                  })}
                </span>
              {:else}
                <Button
                  size="sm"
                  variant="primary"
                  disabled={busy || !currentTarget || !publicationFiles[entry.digest]}
                  onclick={() => void inspectPublication(entry)}
                >
                  <FileCheck2 size={14} aria-hidden="true" />
                  {tr("wizard.blueprint.gallery.inspect")}
                </Button>
                <Button
                  size="sm"
                  variant="secondary"
                  onclick={() => openForkForPublication(entry)}
                >
                  <GitFork size={14} aria-hidden="true" />
                  {tr("wizard.blueprint.gallery.fork")}
                </Button>
              {/if}
              <Button
                size="sm"
                variant="secondary"
                onclick={() => toggleCompare(key)}
              >
                <ArrowLeftRight size={14} aria-hidden="true" />
                {comparing
                  ? tr("wizard.blueprint.gallery.comparing")
                  : tr("wizard.blueprint.gallery.compare")}
              </Button>
            </div>
          </article>
        {/each}
      </div>
    </section>
  {/if}

  <section class="panel" aria-labelledby="{uid}-private" data-testid="gallery-private-exchange">
    <h3 id="{uid}-private">
      <Upload size={15} aria-hidden="true" />
      {tr("wizard.blueprint.gallery.privateSection")}
    </h3>
    <p class="note">{tr("wizard.blueprint.gallery.privateNote")}</p>
    <div class="private-row">
      <input
        type="file"
        accept=".json,application/json"
        aria-label={tr("wizard.blueprint.pick.fileLabel")}
        onchange={(event) => {
          privateFile = event.currentTarget.files?.[0];
        }}
      />
      <Button
        size="sm"
        variant="secondary"
        disabled={busy || !currentTarget || !privateFile}
        onclick={() => void inspectPrivateFile()}
      >
        {tr("wizard.blueprint.pick.check")}
      </Button>
    </div>
  </section>

  {#if forkTarget}
    <section class="panel" data-testid="gallery-fork-panel">
      <header class="panel-head">
        <h3>
          <GitFork size={16} aria-hidden="true" />
          {tr("wizard.blueprint.gallery.forkTitle")} · {forkTarget.sourceLabel}
        </h3>
        <Button
          size="sm"
          variant="secondary"
          onclick={() => (forkTarget = null)}
        >
          ✕
        </Button>
      </header>
      <p class="note">{tr("wizard.blueprint.gallery.forkNote")}</p>
      <form class="fork-form" onsubmit={submitFork}>
        {#if !forkTarget.source}
          <label class="field">
            <span>{tr("wizard.blueprint.pick.fileLabel")}</span>
            <input
              type="file"
              accept=".json,application/json"
              required
              onchange={(event) => {
                const chosen = event.currentTarget.files?.[0];
                if (chosen && forkTarget) {
                  forkTarget = { ...forkTarget, source: { file: chosen } };
                }
              }}
            />
          </label>
        {/if}
        <div class="fork-grid">
          <label class="field">
            <span>{tr("wizard.blueprint.gallery.forkPublisher")}</span>
            <input
              class="input"
              type="text"
              required
              bind:value={forkPublisher}
              placeholder="my-household"
            />
          </label>
          <label class="field">
            <span>{tr("wizard.blueprint.gallery.forkId")}</span>
            <input
              class="input"
              type="text"
              required
              bind:value={forkId}
              placeholder={forkTarget.suggestedId}
            />
          </label>
          <label class="field">
            <span>{tr("wizard.blueprint.gallery.forkVersion")}</span>
            <input
              class="input"
              type="text"
              required
              bind:value={forkVersion}
              placeholder="1.0.0"
            />
          </label>
          <label class="field">
            <span>{tr("wizard.blueprint.gallery.forkLicense")}</span>
            <select class="input" bind:value={forkLicense}>
              {#each allowedForkLicenses(forkTarget.parentLicense) as lic (lic)}
                <option value={lic}>{lic}</option>
              {/each}
            </select>
          </label>
        </div>
        <div class="card-actions">
          <Button
            type="submit"
            size="sm"
            variant="primary"
            disabled={forkBusy || !forkTarget.source}
            testId="gallery-fork-submit"
          >
            {tr("wizard.blueprint.gallery.forkSubmit")}
          </Button>
        </div>
      </form>
      {#if forkError}
        <ErrorCallout message={tr(forkError)} />
      {/if}
      {#if forkResult}
        <div class="fork-ready" data-testid="gallery-fork-ready">
          <p>{tr("wizard.blueprint.gallery.forkReady")}</p>
          <div class="card-actions">
            <Button
              size="sm"
              variant="secondary"
              onclick={() =>
                forkResult &&
                downloadJson("publication.json", forkResult.publication)}
            >
              <Download size={14} aria-hidden="true" />
              {tr("wizard.blueprint.gallery.forkDownloadPub")}
            </Button>
            <Button
              size="sm"
              variant="secondary"
              onclick={() =>
                forkResult &&
                downloadJson("blueprint.json", forkResult.blueprint)}
            >
              <Download size={14} aria-hidden="true" />
              {tr("wizard.blueprint.gallery.forkDownloadBlueprint")}
            </Button>
          </div>
        </div>
      {/if}
    </section>
  {/if}

  {#if problem}
    <ErrorCallout message={tr(problem)} />
  {/if}

  {#if report}
    <div data-testid="gallery-inspection-report">
      <Report
        {report}
        {limit}
        {busy}
        onrepair={handleRepair}
        onapply={onhandoff ? handleApply : undefined}
      />
    </div>
  {/if}
</div>

<style>
  .gallery {
    display: grid;
    gap: 20px;
  }
  .controls,
  .panel {
    display: grid;
    gap: 12px;
    border: 1px solid var(--border);
    border-radius: 16px;
    background: var(--card);
    padding: 16px;
  }
  .control-row,
  .search-row,
  .private-row,
  .panel-head,
  .section-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 10px 14px;
  }
  .card-head {
    display: flex;
    flex-wrap: nowrap;
    align-items: flex-start;
    justify-content: space-between;
    gap: 10px 14px;
  }
  .card-head > div {
    min-width: 0;
  }
  .field {
    display: grid;
    gap: 5px;
    font-size: 12.5px;
    font-weight: 500;
    min-width: 180px;
  }
  .field.grow {
    flex: 1 1 260px;
  }
  .input {
    border-radius: 10px;
    border: 1px solid var(--border);
    background: var(--background);
    color: var(--foreground);
    padding: 7px 10px;
    font-size: 13px;
  }
  .privacy-note {
    display: flex;
    align-items: flex-start;
    gap: 6px;
    margin: 0;
  }
  .privacy-note :global(svg),
  .notice :global(svg) {
    flex: none;
    margin-top: 2px;
  }
  .search-box {
    display: flex;
    align-items: center;
    gap: 8px;
    flex: 1 1 240px;
    border: 1px solid var(--border);
    border-radius: 10px;
    background: var(--background);
    padding: 0 10px;
    color: var(--muted-foreground);
  }
  .search-input {
    border: 0;
    background: transparent;
    color: var(--foreground);
    font-size: 13px;
    padding: 7px 0;
    width: 100%;
    outline: none;
  }
  .filter-pills {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
  .pill {
    border-radius: 999px;
    border: 1px solid var(--border);
    background: var(--background);
    color: var(--muted-foreground);
    font-size: 12px;
    padding: 5px 12px;
    cursor: pointer;
  }
  .pill[aria-pressed="true"] {
    background: var(--primary);
    color: var(--primary-foreground);
    border-color: var(--primary);
  }
  .notice {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    border-radius: 12px;
    border: 1px solid var(--border);
    padding: 12px 14px;
    font-size: 13px;
  }
  .notice.info {
    background: color-mix(in oklab, var(--muted) 55%, transparent);
  }
  .notice.warning {
    border-color: color-mix(in oklab, var(--destructive) 45%, var(--border));
    color: var(--destructive);
  }
  .section {
    display: grid;
    gap: 12px;
  }
  h2,
  h3 {
    display: flex;
    align-items: center;
    gap: 7px;
    font-weight: 600;
    margin: 0;
  }
  h2 {
    font-size: 15px;
  }
  h3 {
    font-size: 14px;
  }
  .card-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(290px, 1fr));
    gap: 14px;
  }
  .card {
    display: flex;
    flex-direction: column;
    gap: 10px;
    border: 1px solid var(--border);
    border-radius: 16px;
    background: var(--card);
    padding: 14px 16px;
  }
  .card[data-trust="revoked"],
  .card[data-trust="withdrawn"] {
    opacity: 0.86;
    border-color: color-mix(in oklab, var(--destructive) 35%, var(--border));
  }
  .meta,
  .note {
    font-size: 12px;
    color: var(--muted-foreground);
    margin: 0;
  }
  .apps {
    font-size: 12.5px;
    margin: 0;
  }
  .extras {
    border: 0;
    margin: 0;
    padding: 0;
  }
  .extra-list {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin-top: 4px;
  }
  .card-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    margin-top: auto;
    padding-top: 4px;
  }
  .trust-pill {
    flex: none;
    white-space: nowrap;
    border-radius: 999px;
    padding: 2px 9px;
    font-size: 11px;
    font-weight: 600;
    border: 1px solid var(--border);
    background: var(--background);
  }
  .trust-pill[data-trust="listed"] {
    color: var(--success);
    border-color: color-mix(in oklab, var(--success) 40%, var(--border));
  }
  .trust-pill[data-trust="revoked"],
  .trust-pill[data-trust="withdrawn"] {
    color: var(--destructive);
    border-color: color-mix(in oklab, var(--destructive) 40%, var(--border));
  }
  .lineage {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    color: var(--muted-foreground);
    margin: 0;
  }
  .blocked-tag {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    font-weight: 600;
    color: var(--destructive);
  }
  .file-attach {
    display: grid;
    gap: 4px;
    font-size: 12px;
  }
  .compare-grid,
  .fork-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
    gap: 12px;
  }
  .compare-col {
    display: grid;
    gap: 4px;
    border-radius: 12px;
    border: 1px solid var(--border);
    padding: 10px 12px;
    background: var(--background);
  }
  .compare-facts {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 14px;
  }
  .chip {
    border-radius: 999px;
    border: 1px solid var(--border);
    padding: 2px 10px;
    font-size: 11.5px;
    background: var(--background);
  }
  .fork-form {
    display: grid;
    gap: 12px;
  }
  .fork-ready {
    display: grid;
    gap: 8px;
    border-top: 1px solid var(--border);
    padding-top: 10px;
    font-size: 13px;
  }
</style>
