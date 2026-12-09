<script lang="ts">
  /**
   * The Creation self-disclosure step: one paired card for the signed-in
   * person who has not told Homelab both axes yet. Saving stores the chosen
   * axes into their own profile; the new homelab then starts with the chosen
   * setup depth, and a homelab that already exists keeps its own. "Skip" is
   * one click and stores nothing (D-2026-10-08-06).
   */
  import { onMount } from "svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import SelfDisclosureAxes from "#lib/components/onboarding/SelfDisclosureAxes.svelte";
  import type {
    SelfDisclosureSetupAutonomy,
    SelfDisclosureTechAffinity,
  } from "#lib/api/operatorProfile.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { operatorExperience } from "#lib/stores/operatorExperience.svelte.js";

  let techAffinity = $state<SelfDisclosureTechAffinity | null>(null);
  let setupAutonomy = $state<SelfDisclosureSetupAutonomy | null>(null);
  let settled = $state(false);
  let saving = $state(false);
  let failed = $state(false);

  onMount(() => {
    void operatorExperience.load().then(() => {
      techAffinity ??= operatorExperience.techAffinity;
      setupAutonomy ??= operatorExperience.setupAutonomy;
    });
  });

  const asked = $derived(
    !settled &&
      authStore.isAuthenticated &&
      operatorExperience.loaded &&
      (!operatorExperience.answeredInHomelab ||
        operatorExperience.setupAutonomy === null),
  );

  async function save() {
    if (saving || (!techAffinity && !setupAutonomy)) return;
    saving = true;
    failed = false;
    try {
      await operatorExperience.save({
        techAffinity: techAffinity ?? undefined,
        setupAutonomy: setupAutonomy ?? undefined,
      });
      settled = true;
    } catch {
      failed = true;
    } finally {
      saving = false;
    }
  }
</script>

{#if asked}
  <section
    class="mx-auto mb-6 max-w-6xl rounded-lg border border-border bg-card p-4 text-sm text-foreground sm:p-5"
    aria-labelledby="creation-profile-title"
    data-testid="creation-profile-card"
  >
    <h2 id="creation-profile-title" class="text-base font-semibold">
      {tr("wizard.selfDisclosure.profile.title")}
    </h2>
    <p class="mt-1 mb-4 text-muted-foreground">
      {tr("wizard.selfDisclosure.profile.body")}
    </p>
    <SelfDisclosureAxes
      name="creation-profile"
      {techAffinity}
      {setupAutonomy}
      onTechAffinityChange={(value) => (techAffinity = value)}
      onSetupAutonomyChange={(value) => (setupAutonomy = value)}
    />
    {#if failed}
      <p class="mt-3 text-destructive" role="alert">
        {tr("wizard.selfDisclosure.profile.saveFailed")}
      </p>
    {/if}
    <div class="mt-4 flex flex-wrap gap-2">
      <Button
        variant="primary"
        testId="creation-profile-save"
        disabled={saving || (!techAffinity && !setupAutonomy)}
        onclick={save}
      >
        {tr("wizard.selfDisclosure.profile.save")}
      </Button>
      <Button
        variant="ghost"
        testId="creation-profile-skip"
        disabled={saving}
        onclick={() => (settled = true)}
      >
        {tr("wizard.selfDisclosure.profile.skip")}
      </Button>
    </div>
  </section>
{/if}
