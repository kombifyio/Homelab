<script lang="ts">
  /**
   * The setup before the creation wizard: a short full-page flow, one
   * question per page, shown once on the first visit where the welcome dialog
   * used to ask for the homelab's name. Pages, in this order, each left out
   * when its answer already exists:
   *
   * 1. Identity — name and favourite colour (shared `StackIdentityStart`).
   * 2. AI notice — only with a Gateway and a signed-in account whose notice
   *    is not current. Only someone who wants to use AI confirms it;
   *    "Continue without AI" writes nothing, so the notice stays due and is
   *    asked again before AI is first used.
   * 3. Access — the wizard's own Access step; the answer is kept for the
   *    first founding run (`#lib/onboarding/setup-access`).
   * 4. Experience — how hands-on the person wants to be.
   *
   * "Later" writes nothing and moves on. The last page leads to `/stacks/new`.
   * Which pages exist is decided once when the setup opens, so an answer given
   * here never removes its page from under Back.
   *
   * The subtree pins `data-finish="kombify"` like the welcome it replaces: it
   * runs before anybody has chosen a design, so there is no choice to honour.
   */
  import { onMount } from "svelte";
  import {
    StackIdentityStart,
    type FavouriteColorId,
    type StackIdentityStartDraft,
    type StackIdentityStartLabels,
  } from "@kombiverselabs/ui/identity";
  import { FAVOURITE_COLORS } from "@kombiverselabs/design/stack-identity/v2";
  import { isMessageKey, tr } from "#lib/i18n.svelte.js";
  import { getStackIdentitySettings } from "#lib/api/auth.js";
  import {
    saveStackIdentityToBackend,
    type StackIdentity,
  } from "#lib/stores/stackIdentity.js";
  import { normalizeStackIdentity } from "#lib/components/open-core/index.js";
  import {
    acknowledgeAiNotice,
    aiNoticeDue,
    readAiUseRecord,
    type AiUseRecord,
  } from "#lib/ai/ai-use.js";
  import {
    loadSetupAccess,
    saveSetupAccess,
  } from "#lib/onboarding/setup-access.js";
  import { operatorExperience } from "#lib/stores/operatorExperience.svelte.js";
  import type {
    SelfDisclosureSetupAutonomy,
    SelfDisclosureTechAffinity,
  } from "#lib/api/operatorProfile.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import {
    createDefaultConfig,
    type AccessModeValue,
    type StackConfig,
  } from "#lib/wizard/index.js";
  import AccessStep from "#lib/components/wizard/steps/AccessStep.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import SetupAiNotice from "./SetupAiNotice.svelte";
  import SetupExperience from "./SetupExperience.svelte";

  type PageKey = "identity" | "ai" | "access" | "experience";

  interface Props {
    /** The setup is done or was passed with "Later" on its last page. */
    onFinish: () => Promise<void> | void;
    /** Nothing is left to ask. */
    onNothingToAsk: () => void;
  }

  let { onFinish, onNothingToAsk }: Props = $props();

  let pages = $state<PageKey[]>([]);
  let index = $state(0);
  let loading = $state(true);
  let saving = $state(false);
  let error = $state("");
  let content = $state<HTMLDivElement>();

  // -- identity --------------------------------------------------------------
  let identity = $state<StackIdentity | null>(null);
  let identityDraft = $state<StackIdentityStartDraft | null>(null);

  // -- AI notice -------------------------------------------------------------
  let aiRecord = $state<AiUseRecord | null>(null);
  let acknowledged = $state(false);

  // -- access ----------------------------------------------------------------
  // The Access step reads a whole config; this one carries only the lane's
  // defaults, so the step shows the same choices it shows in the wizard.
  let accessConfig = $state<StackConfig>(
    createDefaultConfig(
      authStore.deploymentMode === "saas" ? "saas" : "self-hosted",
    ),
  );

  // -- experience ------------------------------------------------------------
  // Prefilled from what is known (a Cloud prefill for guidance); the setup
  // depth starts unchosen, so nothing nobody picked is ever stored.
  let techAffinity = $state<SelfDisclosureTechAffinity | null>(null);
  let setupAutonomy = $state<SelfDisclosureSetupAutonomy | null>(null);

  const page = $derived(pages[index]);
  const last = $derived(index === pages.length - 1);
  const position = $derived(index + 1);

  const identityLabels = $derived<Partial<StackIdentityStartLabels>>({
    title: "",
    name: tr("setup.identity.name"),
    color: tr("setup.identity.color"),
    proposals: tr("setup.identity.proposals"),
    wordmark: tr("setup.identity.wordmark"),
    fingerprint: tr("setup.identity.fingerprint"),
    emblem: tr("setup.identity.emblem"),
    standard: tr("setup.identity.standard"),
    current: tr("setup.identity.current"),
    reroll: tr("setup.identity.reroll"),
  });

  function colorLabel(id: FavouriteColorId, fallback: string): string {
    const key = `setup.identity.colors.${id}`;
    return isMessageKey(key) ? tr(key) : fallback;
  }

  async function decidePages(): Promise<void> {
    const signedIn = authStore.isAuthenticated;
    const [identityAnswer, notice, access] = await Promise.all([
      // Fail-soft throughout: a question whose state cannot be read is left
      // out rather than asked blind.
      getStackIdentitySettings().catch(() => null),
      readAiUseRecord(),
      signedIn ? loadSetupAccess() : Promise.resolve(null),
      operatorExperience.load().catch(() => undefined),
    ]);
    const next: PageKey[] = [];
    // Kombify Cloud may own the identity; then it cannot be renamed here.
    if (identityAnswer?.editable && !identityAnswer.stack_identity?.name) {
      identity = normalizeStackIdentity(identityAnswer.stack_identity);
      next.push("identity");
    }
    if (aiNoticeDue(notice)) {
      aiRecord = notice;
      next.push("ai");
    }
    if (signedIn && !access) next.push("access");
    if (
      signedIn &&
      operatorExperience.loaded &&
      (!operatorExperience.answeredInHomelab ||
        operatorExperience.setupAutonomy === null)
    ) {
      techAffinity = operatorExperience.techAffinity ?? "everyday";
      setupAutonomy = operatorExperience.setupAutonomy;
      next.push("experience");
    }
    pages = next;
    loading = false;
    if (next.length === 0) onNothingToAsk();
  }

  onMount(() => {
    void decidePages();
  });

  function reveal() {
    requestAnimationFrame(() => {
      content?.focus({ preventScroll: true });
      content?.scrollIntoView({ block: "start" });
    });
  }

  async function advance(): Promise<void> {
    error = "";
    if (last) {
      await onFinish();
      return;
    }
    index += 1;
    reveal();
  }

  function back(): void {
    if (index === 0 || saving) return;
    error = "";
    index -= 1;
    reveal();
  }

  async function saveIdentity(): Promise<void> {
    if (!identity || !identityDraft) return;
    const name =
      identityDraft.name || tr("introduction.welcome.name_placeholder");
    const color = FAVOURITE_COLORS.find(
      (entry) => entry.id === identityDraft?.color,
    );
    // Only the v1 record exists today: the name, and the favourite colour as
    // its glow (the colour's `legacy_hex`). The chosen v2 proposal (wordmark,
    // fingerprint or emblem) has no storage yet and is not kept anywhere; it
    // is not faked into a v1 field either.
    await saveStackIdentityToBackend({
      ...identity,
      name,
      glowColorOverride: color?.legacy_hex ?? identity.glowColorOverride,
    });
  }

  async function primary(): Promise<void> {
    if (saving) return;
    if (page === "ai" && !acknowledged) return;
    saving = true;
    error = "";
    try {
      if (page === "identity") await saveIdentity();
      else if (page === "ai") aiRecord = await acknowledgeAiNotice(aiRecord);
      else if (page === "access")
        await saveSetupAccess({
          mode: accessConfig.network.accessMode,
          domainBase: accessConfig.network.domainBase ?? "",
        });
      else if (page === "experience")
        await operatorExperience.save({
          techAffinity: techAffinity ?? undefined,
          setupAutonomy: setupAutonomy ?? undefined,
        });
    } catch {
      error = tr(page === "ai" ? "setup.ai.saveFailed" : "setup.saveFailed");
      saving = false;
      return;
    }
    saving = false;
    await advance();
  }

  /**
   * "Later", and "Continue without AI" on the notice: nothing is written, the
   * question stays open.
   */
  async function later(): Promise<void> {
    if (saving) return;
    await advance();
  }

  const primaryLabel = $derived(
    page === "ai"
      ? tr("setup.ai.confirm")
      : last
        ? tr("introduction.welcome.cta")
        : tr("setup.continue"),
  );
</script>

<!-- data-finish is pinned, not inherited: see the file header. -->
<div
  class="setup"
  data-finish="kombify"
  role="dialog"
  aria-modal="true"
  aria-label={tr("setup.label")}
  data-testid="first-run-setup"
>
  <div class="setup__inner">
    {#if loading}
      <LoadingNote label={tr("common.loading")} />
    {:else if page}
      <nav class="dots" aria-label={tr("setup.label")}>
        <ol>
          {#each pages as key, dot (key)}
            <li
              class:current={dot === index}
              class:done={dot < index}
              aria-current={dot === index ? "step" : undefined}
            >
              <span class="sr-only"
                >{tr("setup.progress", {
                  current: dot + 1,
                  total: pages.length,
                })}</span
              >
            </li>
          {/each}
        </ol>
      </nav>

      <div class="setup__content" bind:this={content} tabindex="-1">
        {#if page === "identity"}
          <div class="step" data-testid="setup-identity">
            <header class="heading">
              <p class="eyebrow">{tr("setup.identity.eyebrow")}</p>
              <h1>{tr("introduction.welcome.name_label")}</h1>
              <p class="intro">{tr("introduction.welcome.name_hint")}</p>
            </header>
            <!-- Back to this page keeps what was typed and picked. -->
            <StackIdentityStart
              name={identityDraft?.name}
              color={identityDraft?.colorPicked ? identityDraft.color : null}
              labels={identityLabels}
              {colorLabel}
              onChange={(draft) => (identityDraft = draft)}
            />
          </div>
        {:else if page === "ai"}
          <SetupAiNotice
            {position}
            {acknowledged}
            {saving}
            onAcknowledgedChange={(checked) => (acknowledged = checked)}
          />
        {:else if page === "access"}
          <AccessStep
            config={accessConfig}
            onAccessModeSelect={(mode: AccessModeValue) => {
              accessConfig.network.accessMode = mode;
              accessConfig.network.accessModeSelected = true;
            }}
            onDomainBaseChange={(domain: string) => {
              accessConfig.network.domainBase = domain;
            }}
          />
        {:else if page === "experience"}
          <SetupExperience
            {position}
            {techAffinity}
            {setupAutonomy}
            onTechAffinityChange={(value) => (techAffinity = value)}
            onSetupAutonomyChange={(value) => (setupAutonomy = value)}
          />
        {/if}
      </div>

      {#if error}
        <p class="error" role="alert" data-testid="setup-error">{error}</p>
      {/if}

      <footer class="nav" data-testid="setup-footer">
        <div class="nav__start">
          {#if index > 0}
            <button
              type="button"
              data-kx="control"
              class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
              disabled={saving}
              onclick={back}
              data-testid="setup-back"
            >
              ← {tr("wizard.navigation.back")}
            </button>
          {/if}
        </div>
        <div class="nav__end">
          <button
              type="button"
              data-kx="control"
              class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-3 py-1.5 text-sm font-medium text-muted-foreground disabled:pointer-events-none disabled:opacity-50"
              disabled={saving}
              onclick={() => void later()}
              data-testid="setup-later"
            >
              {tr(page === "ai" ? "setup.ai.without" : "setup.later")}
            </button>
          <button
            type="button"
            data-kx="control"
            data-variant="primary"
            class="inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-lg px-4 py-2 text-sm font-medium disabled:pointer-events-none disabled:opacity-50"
            disabled={saving || (page === "ai" && !acknowledged)}
            aria-busy={saving ? "true" : undefined}
            onclick={() => void primary()}
            data-testid="setup-primary"
          >
            {saving ? tr("setup.saving") : primaryLabel}
          </button>
        </div>
      </footer>
    {/if}
  </div>
</div>

<style>
  /*
   * A full page over the shell, in the introduction's z-index range: the two
   * never render together, and sharing it keeps one ceiling in the product.
   */
  .setup {
    position: fixed;
    inset: 0;
    z-index: 2147483500;
    overflow-y: auto;
    overscroll-behavior: contain;
    background: var(--background);
    color: var(--foreground);
  }
  .setup__inner {
    box-sizing: border-box;
    width: 100%;
    max-width: 56rem;
    min-height: 100%;
    margin-inline: auto;
    padding: 40px 16px 32px;
    display: flex;
    flex-direction: column;
  }
  .setup__content {
    flex: 1 0 auto;
    min-width: 0;
    outline: none;
    scroll-margin-top: 24px;
  }
  .dots ol {
    display: flex;
    gap: 8px;
    margin: 0 0 28px;
    padding: 0;
    list-style: none;
  }
  .dots li {
    width: 8px;
    height: 8px;
    border-radius: 999px;
    background: var(--muted);
    transition:
      width 160ms ease,
      background 160ms ease;
  }
  .dots li.done {
    background: color-mix(in oklch, var(--primary) 45%, var(--muted));
  }
  .dots li.current {
    width: 24px;
    background: var(--primary);
  }
  .step {
    display: grid;
    gap: 32px;
  }
  .heading {
    padding-block: 14px 2px;
  }
  .eyebrow {
    margin-bottom: 9px;
    color: var(--primary);
    font-size: 10px;
    font-weight: 650;
    letter-spacing: 0.12em;
    text-transform: uppercase;
  }
  h1 {
    font-size: clamp(27px, 3vw, 36px);
    font-weight: 600;
    letter-spacing: -0.035em;
    line-height: 1.15;
    text-wrap: balance;
  }
  .intro {
    max-width: 65ch;
    margin-top: 14px;
    color: var(--muted-foreground);
    font-size: 14px;
    line-height: 1.75;
  }
  .error {
    margin-top: 20px;
    font-size: 13px;
    color: var(--destructive);
  }
  .nav {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-top: 40px;
    padding-top: 24px;
    border-top: 1px solid var(--border);
  }
  .nav__start {
    min-width: 6rem;
  }
  .nav__end {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: flex-end;
    gap: 8px;
  }
  @media (min-width: 640px) {
    .setup__inner {
      padding-inline: 32px;
    }
  }
</style>
