import type { CanonicalUseCaseGoalKey } from "./standardBundle.js";

/** The Cloud Builder sends preferences, not deployment instructions. */
export const BUILDER_GOALS = {
  photos: "photos",
  media: "media",
  documents: "files",
  passwords: "vault",
  "smart-home": "smart-home",
  games: "game",
  mail: "mail",
  network: null,
  automation: null,
  ai: "ai",
  development: "dev",
  website: null,
} satisfies Record<string, CanonicalUseCaseGoalKey | null>;

// Both directions use exactly the Builder choices with a wizard counterpart.
export const CLOUD_SETUP_GOALS = Object.values(BUILDER_GOALS).filter(
  (goal) => goal !== null,
);

/** Cloud carries only setup picks. They never become profile answers. */
export function managedSetupGoals(
  params: Pick<URLSearchParams, "getAll">,
): CanonicalUseCaseGoalKey[] {
  const values = params.getAll("managed_goals");
  const raw = values[0];
  if (values.length !== 1 || !raw || raw.length > 100) return [];
  const goals = raw.split(",");
  const known = CLOUD_SETUP_GOALS.filter((goal) => goals.includes(goal));
  return known.length === goals.length ? known : [];
}
