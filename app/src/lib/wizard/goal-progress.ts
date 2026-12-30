import { SvelteMap } from "svelte/reactivity";
import type { GoalsSlice } from "#lib/creation/core/slices.js";

// Each edit replaces the affected entry, even when the map as a whole changes
// for a different use case. Keep just those identities in the wizard session.
// No progress flags, copies of answers or extra fields go into the run or draft.
function currentChoice(config: GoalsSlice, id: string, release?: string) {
  return [
    release,
    config.useCaseSettings?.[id],
    config.useCaseCapabilities?.[id],
    config.useCaseSetupAnswers?.[id],
    config.useCaseAccess?.[id],
    config.workloadBootstrapLevels?.[id],
  ] as const;
}

export class GoalProgress {
  #confirmed = new SvelteMap<string, ReturnType<typeof currentChoice>>();

  confirm(config: GoalsSlice, id: string, release?: string) {
    this.#confirmed.set(id, currentChoice(config, id, release));
  }

  matches(config: GoalsSlice, id: string, release?: string) {
    const confirmed = this.#confirmed.get(id);
    return (
      !!confirmed &&
      currentChoice(config, id, release).every(
        (value, index) => confirmed[index] === value,
      )
    );
  }

  forget(id: string) {
    if (id === "everything") this.#confirmed.clear();
    else this.#confirmed.delete(id);
  }
}
