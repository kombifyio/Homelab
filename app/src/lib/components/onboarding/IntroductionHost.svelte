<script lang="ts">
  /**
   * Mounts the introduction and owns when it runs.
   *
   * It auto-starts once on a true first visit, and otherwise waits for the
   * user menu to ask. It never touches the journey: finishing the
   * introduction completes no task, and completing a task never closes the
   * introduction.
   *
   * A start opens the first-run setup (`FirstRunSetup`), which asks what is
   * still open and leads into the existing creation flow; with nothing left
   * to ask, the optional tour runs instead. The tour stays replayable;
   * appearance stays on the settings surface.
   */
  import { onMount } from "svelte";
  import { page } from "$app/state";
  import { goto } from "$app/navigation";
  import { Introduction } from "@kombiverselabs/ui/onboarding";

  import {
    INTRODUCTION_START_EVENT,
    HOMELAB_INTRODUCTION,
    markIntroductionCompleted,
    markIntroductionDismissed,
    markIntroductionStarted,
    readIntroduction,
    shouldAutoStartIntroduction,
  } from "#lib/onboarding/introduction.js";
  import { resolveOnboardingMessage } from "#lib/onboarding/journey.js";
  import { onboardingStore } from "#lib/onboarding/store.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import FirstRunSetup from "./FirstRunSetup.svelte";

  type Phase = "idle" | "setup" | "tour";

  let phase = $state<Phase>("idle");
  let setupPrincipal = $state(authStore.currentUser);

  const open = $derived(phase === "tour");

  function start(tourOnly = false): void {
    markIntroductionStarted();
    if (tourOnly) {
      phase = "tour";
      return;
    }
    setupPrincipal = authStore.currentUser;
    phase = "setup";
  }

  async function beginCreation(): Promise<void> {
    await goto("/stacks/new");
    finish();
  }

  function dismiss(stopId: string): void {
    markIntroductionDismissed(stopId);
    phase = "idle";
  }

  function finish(): void {
    markIntroductionCompleted();
    phase = "idle";
  }

  onMount(() => {
    const onRequest = (event: Event) =>
      start(
        (event as CustomEvent<{ tourOnly?: boolean }>).detail?.tourOnly ===
          true,
      );
    window.addEventListener(INTRODUCTION_START_EVENT, onRequest);
    return () => {
      window.removeEventListener(INTRODUCTION_START_EVENT, onRequest);
    };
  });

  // The setup belongs to the session that opened it. A new account starts a
  // fresh introduction.
  $effect(() => {
    if (phase !== "setup" || authStore.currentUser === setupPrincipal) return;
    phase = "idle";
  });

  // Wait for the journey before deciding: "has this user done anything yet"
  // is a question only the loaded record can answer, and guessing it wrong
  // means interrupting somebody who is already at home here.
  let decided = false;
  $effect(() => {
    const journey = onboardingStore.resolved;
    if (decided || !journey || page.url.pathname !== "/dashboard") return;
    decided = true;
    if (
      shouldAutoStartIntroduction(readIntroduction(), {
        completedCount: journey.steps.filter((step) => step.done).length,
        dismissed: journey.status === "dismissed",
      })
    ) {
      start();
    }
  });
</script>

{#if phase === "setup"}
  <FirstRunSetup
    onFinish={beginCreation}
    onNothingToAsk={() => (phase = "tour")}
  />
{/if}

<Introduction
  {open}
  stops={HOMELAB_INTRODUCTION}
  resolveMessage={resolveOnboardingMessage}
  navigate={(route) => void goto(route)}
  onComplete={finish}
  onDismiss={(stopId) => dismiss(stopId)}
/>
