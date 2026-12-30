import type {
  UseCaseCapability,
  UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import type { GoalsSlice } from "#lib/creation/core/slices.js";
import type { SavedSetup } from "./stored-decisions.js";

type Answers = Record<string, string[]>;

/** Narrow the saved layer to existing, executable release choices. No
 * stored answer, access or server setting can turn on a workload here.
 * Prefer an explicit draft value, including false, off and a withdrawal. */
export function inheritSetup(
  goal: string,
  view: UseCaseCatalogView,
  saved: SavedSetup | undefined,
  settings: Record<string, string | boolean>,
  modules: Record<string, string>,
  answers: Answers,
  picker: UseCaseCapability | undefined,
  restoring: boolean,
) {
  if (!saved) return;
  const prior = saved.settings[goal];
  const choices = saved.capabilities[goal];
  // A withdrawal is meaningful only while the saved choice it referred
  // to is still present. Never expire a fresh edit against an older read.
  if (goal === "mail" && restoring) {
    if (answers.backend?.length === 0 && !prior?.backend)
      delete answers.backend;
    if (
      answers["tool-node-role"]?.length === 0 &&
      choices?.["node-role"] !== "stalwart"
    )
      delete answers["tool-node-role"];
  }
  const role = modules["node-role"];
  const withdrawnClient =
    goal === "mail" && role === "stalwart" && answers.backend?.length === 0;
  const withdrawnServer =
    goal === "mail" &&
    role === undefined &&
    (settings.backend === "roundcube" || settings.backend === "snappymail") &&
    answers["tool-node-role"]?.length === 0;
  const app = prior?.backend ?? (picker && choices?.[picker.id]);
  if (
    !settings.backend &&
    (!picker ||
      !modules[picker.id] ||
      modules[picker.id] === picker.default.id) &&
    !withdrawnClient &&
    typeof app === "string" &&
    view.components.some(
      (entry) =>
        entry.id === app &&
        (entry.role === "primary" || entry.role === "alternative") &&
        entry.realization !== "recorded",
    )
  )
    settings.backend = app;
  if (
    goal === "mail" &&
    (!role || role === "roundcube") &&
    !withdrawnServer &&
    choices?.["node-role"] === "stalwart" &&
    view.capabilities?.some(
      (entry) =>
        entry.id === "node-role" &&
        entry.alternative?.id === "stalwart" &&
        entry.alternative.realization === "install",
    )
  ) {
    if (role === "roundcube" && !settings.backend) settings.backend = role;
    modules["node-role"] = "stalwart";
  }

  if (goal !== "files" && goal !== "dev") return;
  if (goal === "dev" && modules["agent-harness"] === undefined) {
    const harness = view.capabilities?.find(
      (module) => module.id === "agent-harness",
    );
    const choice = choices?.["agent-harness"];
    if (
      harness &&
      choice &&
      (choice === "off" ||
        (choice === harness.default.id &&
          harness.default.realization === "install"))
    )
      modules[harness.id] = choice;
  }
  for (const setting of view.settings) {
    if (
      setting.kind !== "toggle" ||
      !setting.workloadRef ||
      setting.realization !== "install"
    )
      continue;
    const module = view.capabilities?.find(
      (item) =>
        !item.required &&
        item.default.workloadRef === setting.workloadRef &&
        item.default.realization === "install",
    );
    if (!module || module.id in modules) continue;
    const choice = choices?.[module.id];
    const toggle = prior?.[setting.id];
    // An older draft can say "on" without naming the tool. Keep an
    // existing installing choice in that case, never infer one from a
    // saved wish. Off and a new explicit tool remain deliberate edits.
    if (
      setting.id in settings &&
      !(settings[setting.id] === true && choice && choice !== "off")
    )
      continue;
    if (
      choice &&
      (choice === "off" ||
        choice === module.default.id ||
        (choice === module.alternative?.id &&
          module.alternative.realization === "install"))
    )
      modules[module.id] = choice;
    else if (!choice && typeof toggle === "boolean")
      settings[setting.id] = toggle;
  }
}

/** A decision is withdrawn only when the owner could see it. An explicit
 * empty answer is distinct from an absent question in a partial draft. */
export function withdrawMailClient(config: GoalsSlice, next: Answers) {
  const values = { ...config.useCaseSettings?.mail };
  if (typeof values.backend !== "string") return;
  delete values.backend;
  const settings = { ...config.useCaseSettings };
  if (Object.keys(values).length) settings.mail = values;
  else delete settings.mail;
  config.useCaseSettings = settings;
  next.backend = [];
}
