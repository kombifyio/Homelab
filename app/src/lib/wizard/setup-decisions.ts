import type {
  UseCaseBundle,
  UseCaseCapability,
  UseCaseCapabilityOption,
  UseCaseCatalogView,
  UseCaseSetting,
} from "#lib/api/useCaseCatalog.js";
import type { SetupConflict } from "#lib/creation/core/validation.js";
import type { SavedSetup } from "./stored-decisions.js";
import { inheritSetup } from "./saved-setup.js";
import { hasHomeAssistantOnlySettings } from "#lib/components/wizard/creation-goal-card/smart-home-mail-setup.js";
import type { GoalsSlice } from "#lib/creation/core/slices.js";

/** These are separate Immich applications. Ask before abandoning a
 * chosen extra to start an encrypted library, including on draft resume. */
export const IMMICH_EXTRAS = ["kiosk", "power-tools", "public-sharing"] as const;

/** Only a direct one-app binding belongs to the picker. In particular,
 * inference is shared by several AI stacks and has its own tool question. */
function directApp(goal: string, option: UseCaseCapabilityOption): boolean {
  return (
    option.workloadRef === goal &&
    option.realization === "install" &&
    option.id === option.alternativeRef &&
    !option.alternativeRefs?.length
  );
}

export function pickerCapability(goal: string, view: UseCaseCatalogView) {
  const options = view.settings.find((s) => s.id === "backend")?.options;
  return view.capabilities?.find(
    (capability) =>
      capability.required &&
      directApp(goal, capability.default) &&
      options?.some((option) => option.id === capability.default.id) &&
      (!capability.alternative ||
        (directApp(goal, capability.alternative) &&
          options.some((option) => option.id === capability.alternative?.id))),
  );
}

/** An installing toggle and an optional module naming the same workload
 * are two ways to ask for the same thing. Only the module can name Papra
 * or OpenCode instead of the workload's first tool. */
export function addOnCapability(
  view: UseCaseCatalogView,
  setting: UseCaseSetting,
): UseCaseCapability | undefined {
  if (
    setting.kind !== "toggle" ||
    setting.realization !== "install" ||
    !setting.workloadRef
  )
    return;
  return view.capabilities?.find(
    (entry) =>
      !entry.required &&
      entry.default.realization === "install" &&
      entry.default.workloadRef === setting.workloadRef,
  );
}

/** These controls must be reachable even if the draft contains several
 * goals but a link initially focused one of them. */
export function setupConflict(
  config: GoalsSlice,
  goal: string,
): SetupConflict | undefined {
  const values = config.useCaseSettings?.[goal];
  const modules = config.useCaseCapabilities?.[goal];
  if (goal === "photos" && values?.backend === "ente-photos" &&
      IMMICH_EXTRAS.some((id) => values[id] === true))
    return "photos-extras";
  if (goal === "files") {
    // Older guides injected the required module's default after an unrelated
    // edit. A different, non-default tool is a real second selection.
    if (
      modules?.storage === "nextcloud" &&
      values?.backend &&
      values.backend !== "nextcloud"
    )
      return "files-app";
    const office =
      modules?.office === undefined
        ? values?.["office-editing"] === true
        : modules.office === "euro-office";
    if (office && (values?.backend ?? modules?.storage) !== "nextcloud")
      return "files-office";
  }
  if (goal === "ai") {
    if (values?.backend === "anythingllm" && modules?.chat === "open-webui")
      return "ai-chat";
    const wantsAnything =
      values?.backend === "anythingllm" || modules?.chat === "anythingllm";
    if (
      wantsAnything &&
      modules?.["document-parsing"] &&
      modules["document-parsing"] !== "off"
    )
      return "ai-documents";
  }
  if (goal === "dev") {
    if (
      modules?.git === "forgejo" &&
      values?.backend &&
      values.backend !== "forgejo"
    )
      return "dev-app";
    if (
      modules?.["ci-workflows"] === "forgejo-runner" &&
      (values?.backend ?? "gitea") !== "forgejo"
    )
      return "dev-runner";
    if (
      modules?.["agent-harness"] === "openhands" &&
      config.goals?.ai !== true
    )
      return "dev-ai";
  }
  if (goal === "smart-home") {
    if (values?.backend === "openhab" && hasHomeAssistantOnlySettings(values))
      return "smart-home-openhab";
    if (
      values?.["instance-origin"] === "new" &&
      values?.["matter-server"] === true &&
      values?.["lan-discovery"] !== true
    )
      return "smart-home-matter";
  }
  if (
    goal === "mail" &&
    modules?.["node-role"] === "stalwart" &&
    (values?.backend === "snappymail" || values?.backend === "roundcube")
  )
    return "mail-role";
  return undefined;
}

export function setupConflicts(config: GoalsSlice): SetupConflict[] {
  return (["files", "photos", "ai", "dev", "smart-home", "mail"] as const).flatMap((goal) => {
    if (!config.goals?.[goal]) return [];
    const conflict = setupConflict(config, goal);
    return conflict ? [conflict] : [];
  });
}

type Answers = Record<string, string[]>;
type Settings = Record<string, string | boolean>;

/** A bundled add-on and its peers can be turned off independently. The
 * bundle opens their question, whose default is the release's own set. */
export function separateBundle(
  view: UseCaseCatalogView,
  bundle: UseCaseBundle,
) {
  return (
    bundle.capabilities.length > 1 &&
    bundle.defaults.some((id) =>
      view.settings.some(
        (setting) => addOnCapability(view, setting)?.id === id,
      ),
    )
  );
}

function recoverBundle(
  view: UseCaseCatalogView,
  bundle: UseCaseBundle,
  selected: Record<string, string>,
  answers: Answers,
) {
  const members =
    view.capabilities?.filter((item) =>
      bundle.capabilities.includes(item.id),
    ) ?? [];
  const key = "bundle-" + bundle.id;
  const active = new Set(answers[key] ?? []);
  for (const item of members) {
    const value = selected[item.id];
    const tool = "tool-" + item.id;
    if (value === "off") {
      // A recorded tool is still a wish, never an installing selection.
      if (
        item.alternative?.realization === "recorded" &&
        answers[tool]?.[0] === item.alternative.id
      )
        continue;
      active.delete(item.id);
      delete answers[tool];
    } else if (
      value &&
      (value === item.default.id || value === item.alternative?.id)
    ) {
      active.add(item.id);
      if (item.alternative) answers[tool] = [value];
    }
  }
  if (active.size) {
    answers.bundles = [...new Set([...(answers.bundles ?? []), bundle.id])];
    answers[key] = [...active];
  } else if (answers.bundles?.includes(bundle.id)) {
    answers[key] = [];
  } else delete answers[key];
}

/** A stored draft might only have the installing toggle, or only a tool.
 * Recover the question that owns it. A saved off wins over an old toggle
 * so opening a draft can never turn an explicit refusal into an install. */
function recoverAddOn(
  view: UseCaseCatalogView,
  module: UseCaseCapability,
  toggle: string,
  settings: Settings,
  selected: Record<string, string>,
  answers: Answers,
) {
  const bundle = view.bundles?.find((item) =>
    item.defaults.includes(module.id),
  );
  const group = bundle ? "bundles" : "capabilities";
  const member = bundle?.id ?? module.id;
  const tool = "tool-" + module.id;
  const previous = selected[module.id];
  // Guided wishes never grant execution. Only a value already present in
  // the executable settings or capabilities can enable an add-on on load.
  const saved = settings[toggle];
  if (previous === undefined && typeof saved !== "boolean") {
    if (
      bundle &&
      separateBundle(view, bundle) &&
      bundle.capabilities.some((id) => selected[id] !== undefined)
    )
      recoverBundle(view, bundle, selected, answers);
    return;
  }
  if (
    previous !== undefined &&
    previous !== "off" &&
    previous !== module.default.id &&
    previous !== module.alternative?.id
  )
    return;
  const value = previous ?? (saved === true ? module.default.id : "off");
  const on = value !== "off";
  selected[module.id] = value;
  if (bundle && separateBundle(view, bundle)) {
    recoverBundle(view, bundle, selected, answers);
  } else {
    const peers = view.bundles?.length
      ? view.bundles.filter((b) => b.required || b.enabledByDefault)
      : view.capabilities?.filter((c) => !c.required && c.enabledByDefault);
    const choices = answers[group] ?? peers?.map((item) => item.id) ?? [];
    answers[group] = on
      ? [...new Set([...choices, member])]
      : choices.filter((id) => id !== member);
    if (on && module.alternative) answers[tool] = [value];
    else delete answers[tool];
  }
  delete settings[toggle];
  if (answers.extras) {
    answers.extras = answers.extras.filter((id) => id !== toggle);
    if (!answers.extras.length) delete answers.extras;
  }
}

/** Only earlier drafts with an ambiguous shorthand need a successful
 * lookup. A fresh setup and unrelated cards still work without it. */
function needsSavedTool(
  view: UseCaseCatalogView,
  picker: UseCaseCapability | undefined,
  settings: Settings,
  modules: Record<string, string>,
) {
  if (
    picker &&
    settings.backend === undefined &&
    modules[picker.id] === picker.default.id
  )
    return true;
  return view.settings.some((setting) => {
    if (settings[setting.id] !== true) return false;
    const module = addOnCapability(view, setting);
    return (
      module?.alternative?.realization === "install" &&
      modules[module.id] === undefined
    );
  });
}

/** Reconcile only the selected goal's own catalog decisions after loading
 * both the draft and the release. A failed earlier-home lookup (null)
 * differs from having no previous home to check. Never rewrite a reservation. */
export function reconcileSetupDecisions(
  config: GoalsSlice,
  catalog: ReadonlyMap<string, UseCaseCatalogView>,
  saved?: SavedSetup | null,
  restoring = false,
): ("files" | "dev")[] {
  const unresolved: ("files" | "dev")[] = [];
  for (const [goal, view] of catalog) {
    if (!config.goals?.[goal as keyof typeof config.goals]) continue;
    const settings = { ...config.useCaseSettings?.[goal] };
    const selected = { ...config.useCaseCapabilities?.[goal] };
    const answers = { ...config.useCaseSetupAnswers?.[goal] };
    const picker = pickerCapability(goal, view);
    if (
      saved === null &&
      (goal === "files" || goal === "dev") &&
      needsSavedTool(view, picker, settings, selected)
    ) {
      unresolved.push(goal);
      continue;
    }
    if (
      !picker &&
      goal !== "mail" &&
      !view.settings.some((setting) => addOnCapability(view, setting))
    )
      continue;
    inheritSetup(
      goal,
      view,
      saved ?? undefined,
      settings,
      selected,
      answers,
      picker,
      restoring,
    );
    if (picker) {
      if (answers.bundles) {
        const hidden = view.bundles?.filter(
          (b) => b.required && b.capabilities.every((id) => id === picker.id),
        );
        answers.bundles = answers.bundles.filter(
          (id) => !hidden?.some((b) => b.id === id),
        );
      }
      const tool = "tool-" + picker.id;
      // The unfiltered guide used to inject the required module even
      // after an unrelated edit. A picker click always supplies backend.
      if (
        settings.backend === undefined &&
        selected[picker.id] === picker.default.id
      ) {
        delete selected[picker.id];
        if (answers[tool]?.[0] === picker.default.id) delete answers[tool];
        if (answers.backend?.[0] === picker.default.id) delete answers.backend;
      }
      const app = settings.backend ?? selected[picker.id];
      if (
        typeof app === "string" &&
        view.settings.some(
          (setting) =>
            setting.id === "backend" &&
            setting.options?.some((option) => option.id === app),
        )
      ) {
        settings.backend = app;
        answers.backend = [app];
        const other = selected[picker.id];
        if (!other || other === picker.default.id || other === app) {
          delete answers[tool];
          delete selected[picker.id];
        }
      }
    }
    for (const setting of view.settings) {
      const module = addOnCapability(view, setting);
      if (module)
        recoverAddOn(view, module, setting.id, settings, selected, answers);
    }
    if (
      goal === "mail" &&
      view.capabilities?.some((c) => c.id === "node-role")
    ) {
      const role = selected["node-role"];
      if (typeof settings.backend === "string")
        answers.backend = [settings.backend];
      if (role === "stalwart") answers["tool-node-role"] = [role];
      if (
        role === "roundcube" &&
        (settings.backend === "snappymail" || settings.backend === "roundcube")
      ) {
        delete selected["node-role"];
        if (answers["tool-node-role"]?.length !== 0)
          delete answers["tool-node-role"];
      }
    }
    replace(config, "useCaseSettings", goal, settings);
    replace(config, "useCaseCapabilities", goal, selected);
    replace(config, "useCaseSetupAnswers", goal, answers);
  }
  return unresolved;
}

/** A reserved attempt may resume only with its original payload. Compare
 * it to a new saved layer on copies, including the maps replace can delete
 * from. The card never becomes a second writer of an accepted request. */
export function savedSetupDisagrees(
  config: GoalsSlice,
  catalog: ReadonlyMap<string, UseCaseCatalogView>,
  saved: SavedSetup,
  goal: "files" | "mail" | "dev",
) {
  const view = catalog.get(goal);
  if (!view) return true;
  const copy = {
    ...config,
    useCaseSettings: { ...config.useCaseSettings },
    useCaseCapabilities: { ...config.useCaseCapabilities },
    useCaseSetupAnswers: { ...config.useCaseSetupAnswers },
  };
  reconcileSetupDecisions(copy, new Map([[goal, view]]), saved);
  return Boolean(setupConflict(copy, goal));
}

export function replaceCapabilities(
  config: GoalsSlice,
  goal: string,
  capabilities: Record<string, string>,
) {
  replace(config, "useCaseCapabilities", goal, capabilities);
}

/** Replace the map in one write. A pending recommendation must always be
 * invalidated, even on a second click on a newly added draft setting. */
export function replaceSettings(
  config: GoalsSlice,
  goal: string,
  values: Record<string, string | boolean | undefined>,
) {
  // A withdrawn answer leaves no empty setting behind.
  const kept: Record<string, string | boolean> = {};
  for (const [id, value] of Object.entries(values))
    if (value !== undefined) kept[id] = value;
  replace(config, "useCaseSettings", goal, kept);
}

function replace<
  K extends "useCaseSettings" | "useCaseCapabilities" | "useCaseSetupAnswers",
>(
  config: GoalsSlice,
  key: K,
  goal: string,
  values: NonNullable<GoalsSlice[K]>[string],
) {
  const previous = config[key]?.[goal];
  if (previous === undefined && !Object.keys(values).length) return;
  if (
    Object.keys(values).length &&
    JSON.stringify(previous) === JSON.stringify(values)
  )
    return;
  if (Object.keys(values).length) {
    config[key] = { ...config[key], [goal]: values };
  } else {
    const current = config[key];
    if (!current) return;
    const remaining = { ...current };
    delete remaining[goal];
    config[key] = remaining;
  }
}
