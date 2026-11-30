/**
 * How hands-on the signed-in operator wants to be. The person answers it once
 * in the kombify Cloud account setup or in Homelab's first-run setup; Homelab
 * reads it and shows more or fewer guided setup steps by it (`experienceLevel` in `@kombiverselabs/ui/usecase`). A Homelab
 * without Cloud falls back to the experience of its own self-description
 * (KOMBIFY-DESIGN-SYSTEM-STANDARD.md §9.4).
 */
import {
  readCloudExperienceLevel,
  writeCloudExperienceLevel,
} from "#lib/api/cloudProfile.js";
import {
  getOperatorSelfDisclosure,
  putOperatorSelfDisclosure,
  type SelfDisclosureExperience,
} from "#lib/api/operatorProfile.js";

class OperatorExperienceStore {
  experience = $state<SelfDisclosureExperience | null>(null);
  loaded = $state(false);

  private loading: Promise<void> | null = null;

  /** Reads the answer once; nothing reachable reads as unanswered. */
  load(): Promise<void> {
    this.loading ??= readCloudExperienceLevel()
      .then(
        async (level) =>
          level ??
          (await getOperatorSelfDisclosure()
            .then((record) => record.disclosure?.experience ?? null)
            .catch(() => null)),
      )
      .then((level) => {
        this.experience = level;
      })
      .finally(() => {
        this.loaded = true;
      });
    return this.loading;
  }

  /**
   * Stores an answer. The account profile comes first, so every kombify
   * product reads the same level; without a reachable Cloud the Homelab
   * self-description keeps it, merged into the answers already stored there
   * (its write replaces the whole description). Throws when neither took it.
   */
  async save(level: SelfDisclosureExperience): Promise<void> {
    if (!(await writeCloudExperienceLevel(level))) {
      // A failed read stops here: writing without it would drop the rest.
      const stored = (await getOperatorSelfDisclosure()).disclosure ?? {};
      await putOperatorSelfDisclosure(
        { ...stored, experience: level },
        "homelab",
      );
    }
    this.experience = level;
    this.loaded = true;
    this.loading = Promise.resolve();
  }
}

export const operatorExperience = new OperatorExperienceStore();
