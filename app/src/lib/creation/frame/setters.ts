import type { HomeRegion } from "#lib/wizard/home-region.js";
import {
  deriveServicesFromGoals,
  isPlannedUseCaseGoal,
  selectedCanonicalUseCasesFromGoals,
  type AccessModeValue,
  type AudienceConfigKey,
  type CanonicalUseCaseGoalKey,
  type DashboardSurface,
  type GoalConfigKey,
  type StackConfig,
} from "#lib/wizard/index.js";
import type {
  HouseholdPersonDraft,
  HouseholdProfile,
} from "#lib/wizard/household-draft.js";
import { replaceSettings } from "#lib/wizard/setup-decisions.js";

/**
 * A decision about a use case. Stored only when set explicitly; the catalog
 * keeps the defaults. The frame owns the answers, the step only reports.
 */
export function setUseCaseSettingValue(
  config: StackConfig,
  goal: GoalConfigKey,
  settingId: string,
  value: string | boolean,
  markEdited: () => void,
): void {
  markEdited();
  replaceSettings(config, goal, {
    ...config.useCaseSettings?.[goal],
    [settingId]: value,
  });
}

export function setGoalValue(
  config: StackConfig,
  goal: GoalConfigKey,
  value: boolean,
  availableGoals: readonly CanonicalUseCaseGoalKey[],
  markEdited: () => void,
): void {
  markEdited();
  const goals = config.goals;
  if (!goals) return;
  // A planned use case is an intent only: it never counts towards
  // "everything" and is never installed.
  if (isPlannedUseCaseGoal(goal)) {
    goals[goal] = value;
    return;
  }
  const available = availableGoals;
  goals[goal] = value;
  // If "everything" is selected, toggle all currently available use cases.
  if (goal === "everything") {
    for (const useCase of available) goals[useCase] = value;
    goals.everything = value;
  } else if (!available.includes(goal)) {
    goals[goal] = false;
    goals.everything = false;
  } else if (!value) {
    goals.everything = false;
  } else if (
    available.length > 0 &&
    available.every((useCase) => goals[useCase])
  ) {
    goals.everything = true;
  }
}

export function enforceExistingOwnerReuseValue(config: StackConfig): void {
  const { owner, auth } = config;
  owner.bootstrapMode = "none";
  owner.source = "local";
  owner.username = "";
  owner.email = "";
  owner.displayName = "";
  owner.recoveryPassphraseHash = "";
  owner.recoveryMaterialRef = "";
  auth.requirePassword = false;
  auth.requireMfa = false;
  auth.allowPasswordless = false;
}

/** The answers as they go into the run; the owner's secrets are ready by now. */
export function finalizedConfigValue(
  config: StackConfig,
  params: {
    useCaseAccessEnabled: boolean;
    inheritsAccess: boolean;
    region: HomeRegion | undefined;
  },
): StackConfig {
  // Without the flag no access decision leaves the wizard, also none a
  // kept draft still carries.
  if (!params.useCaseAccessEnabled) delete config.useCaseAccess;
  config.wizardType = "easy";
  config.region = params.region;
  const existingOverlay = config.services.headscale;
  deriveServicesFromGoals(config);
  // A joined Node inherits access from its Homelab; the hidden first-run
  // access default must not turn on a new overlay during goal derivation.
  if (params.inheritsAccess) config.services.headscale = existingOverlay;
  return config;
}

export function setAccessModeValue(
  config: StackConfig,
  value: AccessModeValue,
  markEdited: () => void,
): void {
  markEdited();
  config.network.accessMode = value;
  config.network.accessModeSelected = true;
}

export function setDashboardSurfaceValue(
  config: StackConfig,
  value: DashboardSurface,
  markEdited: () => void,
): void {
  markEdited();
  config.dashboardSurface = value;
  config.dashboardSurfaceSelected = true;
}

export function setAudienceValue(
  config: StackConfig,
  audience: AudienceConfigKey,
  value: boolean,
  markEdited: () => void,
): void {
  markEdited();
  config.audience[audience] = value;
  if (audience === "public") config.network.publicAccess = value;
}

export function setHouseholdProfileValue(
  config: StackConfig,
  profile: HouseholdProfile,
  markEdited: () => void,
): void {
  markEdited();
  config.household = {
    profile,
    people: config.household?.people ?? [],
  };
  config.audience.onlyMe = profile === "solo";
  config.audience.familyFriends = profile !== "solo";
}

export function setHouseholdPeopleValue(
  config: StackConfig,
  people: HouseholdPersonDraft[],
  markEdited: () => void,
): void {
  markEdited();
  config.household = {
    profile:
      config.household?.profile ?? (config.audience.onlyMe ? "solo" : "shared"),
    people,
  };
}

export function leaveOutForCapacityValue(
  config: StackConfig,
  goal: string,
  setGoal: (goal: GoalConfigKey, value: boolean) => void,
): void {
  const selected = selectedGoalsOf(config).find((key) => key === goal);
  if (selected) setGoal(selected, false);
}

function selectedGoalsOf(config: StackConfig) {
  return selectedCanonicalUseCasesFromGoals(config.goals);
}
