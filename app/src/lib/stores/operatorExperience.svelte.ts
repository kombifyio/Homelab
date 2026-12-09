/**
 * The signed-in person's two-axis profile, read from and written to Homelab's
 * own self-disclosure (`/api/v1/operator/self-disclosure`), the sole authority
 * (KOMBIFY-DESIGN-SYSTEM-STANDARD.md §9.4):
 *
 * - `techAffinity` decides how much guidance Homelab shows unasked;
 * - `setupAutonomy` proposes the setup depth of the person's future new
 *   stacks. A stack keeps the depth it was created with.
 *
 * The level the person chose in the Cloud account setup is only a
 * read-only prefill for the guidance axis while Homelab has no answer; nothing
 * is written to Cloud from here.
 */
import { readCloudExperienceLevel } from "#lib/api/cloudProfile.js";
import {
  canonicalSelfDisclosure,
  experienceFromTechAffinity,
  getOperatorSelfDisclosure,
  putOperatorSelfDisclosure,
  selfDisclosureExpectation,
  techAffinityFromExperience,
  type OperatorSelfDisclosure,
  type SelfDisclosureExperience,
  type SelfDisclosureSetupAutonomy,
  type SelfDisclosureTechAffinity,
} from "#lib/api/operatorProfile.js";

export interface OperatorProfileAnswers {
  techAffinity?: SelfDisclosureTechAffinity;
  setupAutonomy?: SelfDisclosureSetupAutonomy;
}

class OperatorExperienceStore {
  techAffinity = $state<SelfDisclosureTechAffinity | null>(null);
  setupAutonomy = $state<SelfDisclosureSetupAutonomy | null>(null);
  /** Whether Homelab itself holds a guidance answer (not a Cloud prefill). */
  answeredInHomelab = $state(false);
  loaded = $state(false);

  private loading: Promise<void> | null = null;

  /**
   * The guidance axis in the five-step vocabulary the shared use-case setup
   * reads (`experienceLevel` in `@kombiverselabs/ui/usecase`).
   */
  get experience(): SelfDisclosureExperience | null {
    return experienceFromTechAffinity(this.techAffinity);
  }

  /** Reads the answers once; nothing reachable reads as unanswered. */
  load(): Promise<void> {
    this.loading ??= getOperatorSelfDisclosure()
      .then((record) => canonicalSelfDisclosure(record.disclosure))
      .catch(() => null)
      .then(async (disclosure) => {
        this.answeredInHomelab = Boolean(disclosure?.tech_affinity);
        this.setupAutonomy = disclosure?.setup_autonomy ?? null;
        this.techAffinity =
          disclosure?.tech_affinity ??
          techAffinityFromExperience(
            await readCloudExperienceLevel().catch(() => null),
          ) ??
          null;
      })
      .finally(() => {
        this.loaded = true;
      });
    return this.loading;
  }

  /**
   * Stores the given axes into the Homelab self-disclosure, merged into the
   * answers already stored there (its write replaces the whole description)
   * and conditional on them, so a concurrent edit is never overwritten.
   * Throws when Homelab did not take it; a skipped axis stays as it was.
   */
  async save(answers: OperatorProfileAnswers): Promise<void> {
    // A failed read stops here: writing without it would drop the rest.
    const record = await getOperatorSelfDisclosure();
    const stored = canonicalSelfDisclosure(record.disclosure);
    const saved = await putOperatorSelfDisclosure(
      {
        ...stored,
        ...(answers.techAffinity
          ? { tech_affinity: answers.techAffinity }
          : {}),
        ...(answers.setupAutonomy
          ? { setup_autonomy: answers.setupAutonomy }
          : {}),
      },
      "homelab",
      selfDisclosureExpectation(record),
    );
    this.applySaved(saved.disclosure);
  }

  /** Updates the in-memory cache after an external write (e.g. handoff import). */
  applySaved(disclosure: OperatorSelfDisclosure | null | undefined): void {
    const next = canonicalSelfDisclosure(disclosure ?? undefined);
    this.techAffinity = next.tech_affinity ?? null;
    this.setupAutonomy = next.setup_autonomy ?? null;
    this.answeredInHomelab = Boolean(next.tech_affinity);
    this.loaded = true;
    this.loading = Promise.resolve();
  }
}

export const operatorExperience = new OperatorExperienceStore();
