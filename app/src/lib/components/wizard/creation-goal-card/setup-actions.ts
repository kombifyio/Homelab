import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import type { SetupHardwareHints } from "@kombiverselabs/ui/usecase";
import type { GoalsSlice } from "#lib/creation/core/slices.js";
import type { SetupConflict } from "#lib/creation/core/validation.js";
import { tr } from "#lib/i18n.svelte.js";
import { withdrawMailClient } from "#lib/wizard/saved-setup.js";
import {
  backendChoices,
  defaultBackend,
  supportsCreationChoice,
  type CreationGoal,
} from "#lib/wizard/creationGoals.js";
import { goalSetup } from "./setup-flow.js";
import {
  addOnCapability,
  pickerCapability,
  replaceCapabilities,
  replaceSettings,
  setupConflict,
} from "#lib/wizard/setup-decisions.js";

import {
  ORIGIN,
  smartHomeOrigin,
  smartHomeOriginOpen,
} from "./smart-home-mail-setup.js";

type Answers = Record<string, string[]>;

/** Rebuild just this card. Merging partial guide answers can revive hidden
 * extras, and a workload's defaultAlternative need not be a picker id. */
export function recommendedChoice(
  card: CreationGoal,
  config: GoalsSlice,
  view: UseCaseCatalogView,
  hardware: SetupHardwareHints,
  withoutAccount: boolean,
) {
  const id = card.id;
  const current = config.useCaseSettings?.[id];
  const origin = id === "smart-home" ? smartHomeOrigin(current) : undefined;
  const existing = origin === "existing";
  // Only the person knows whether Home Assistant is already there.
  if (id === "smart-home" && smartHomeOriginOpen(config, view)) return;
  const backend = existing ? "home-assistant" : defaultBackend(view);
  if (
    view.deliverable === false ||
    typeof backend !== "string" ||
    !supportsCreationChoice(view, "backend", backend) ||
    !backendChoices(view).some(
      (app) => app.id === backend && app.realization !== "recorded",
    )
  )
    return;

  const settings: Record<string, string | boolean> = { backend };
  if (origin) settings[ORIGIN] = origin;
  for (const setting of view.settings) {
    // Keep notes such as the mail domain. A quick choice never opts in
    // to device access, discovery, external calls or public sharing.
    const key = setting.id;
    const value = current?.[key];
    if (
      setting.kind === "text" &&
      setting.realization === "recorded" &&
      typeof value === "string"
    )
      settings[key] = value;
    if (
      setting.kind === "toggle" &&
      setting.default === true &&
      [
        "public-sharing",
        "lan-discovery",
        "device-passthrough",
        "open-signups",
        "comfyui-api-nodes",
      ].includes(key)
    )
      settings[key] = false;
  }
  const draft: GoalsSlice = {
    goals: config.goals,
    advanced: config.advanced,
    useCaseSettings: { [id]: settings },
  };
  const { changes } = goalSetup(card, draft, view, hardware, withoutAccount);
  const answers: Answers = { backend: [backend], ...changes?.answers };
  if (changes) {
    for (const [key, value] of changes.settings) {
      if (supportsCreationChoice(view, key, value)) settings[key] = value;
    }
    if (id === "mail") {
      // An absent answer would re-inherit the saved dedicated server.
      storeMailRole(draft, changes.capabilities, answers);
      answers["tool-node-role"] = [];
    }
    storeModules(
      draft,
      id,
      view,
      changes.capabilities,
      answers,
      changes.answers,
    );
  }
  if (setupConflict(draft, id)) return;
  return {
    settings: draft.useCaseSettings?.[id] ?? {},
    capabilities: draft.useCaseCapabilities?.[id] ?? {},
    answers,
  };
}

export function conflictChoices(
  conflict: SetupConflict | undefined,
  app: string | undefined,
  view: UseCaseCatalogView | undefined,
  available: boolean,
  canChoose: (setting: string, value: string) => boolean,
  previousPhotoApp?: string,
) {
  if (!conflict || !view || !available) return {};
  const name = (id: string | undefined) =>
    view.components.find((entry) => entry.id === id)?.name;
  if (conflict === "photos-extras") {
    const alternative = [previousPhotoApp, "immich", "immich-lite"].find(
      (id) =>
        (id === "immich" || id === "immich-lite") &&
        name(id) &&
        canChoose("backend", id),
    );
    const target = alternative && name(alternative);
    return {
      keep: target
        ? tr(
            previousPhotoApp === alternative
              ? "wizard.goals.photos.keepExtras"
              : "wizard.goals.photos.switchExtras",
            { app: target },
          )
        : undefined,
      change:
        name("ente-photos") && canChoose("backend", "ente-photos")
          ? tr("wizard.goals.photos.withoutExtras")
          : undefined,
      alternative,
    };
  }
  if (conflict === "ai-chat") {
    return {
      keep: canChoose("backend", "ollama") ? name("ollama") : undefined,
      change: canChoose("backend", "anythingllm")
        ? name("anythingllm")
        : undefined,
      alternative: "anythingllm",
    };
  }
  if (conflict === "ai-documents") {
    return {
      keep: canChoose("backend", "ollama")
        ? tr("wizard.goals.ai.keepOpenWebuiDocs")
        : undefined,
      change: canChoose("backend", "anythingllm")
        ? tr("wizard.goals.ai.useAnythingllm")
        : undefined,
      alternative: "anythingllm",
    };
  }
  if (conflict === "dev-runner") {
    return {
      keep: canChoose("backend", "forgejo")
        ? tr("wizard.goals.dev.keepForgejoRunner")
        : undefined,
      change: canChoose("backend", "gitea")
        ? tr("wizard.goals.dev.useGiteaWoodpecker")
        : undefined,
      alternative: "gitea",
    };
  }
  if (conflict === "dev-ai") {
    return {
      keep: tr("wizard.goals.dev.removeOpenHands"),
      change: tr("wizard.goals.dev.enableAiForOpenHands"),
      alternative: "ai",
    };
  }
  if (conflict === "smart-home-matter") {
    return {
      keep: tr("wizard.goals.smartHome.removeMatter"),
      change: tr("wizard.goals.smartHome.allowLanForMatter"),
      alternative: "lan-discovery",
    };
  }
  if (conflict === "smart-home-openhab") {
    return {
      keep: canChoose("backend", "home-assistant")
        ? tr("wizard.goals.smartHome.keepHomeAssistant")
        : undefined,
      change: canChoose("backend", "openhab")
        ? tr("wizard.goals.smartHome.useOpenhab")
        : undefined,
      alternative: "openhab",
    };
  }
  if (conflict === "files-office") {
    const current = name(app);
    return {
      keep: current
        ? tr("wizard.goals.files.keepApp", { app: current })
        : tr("wizard.goals.files.withoutOffice"),
      change:
        name("nextcloud") && canChoose("backend", "nextcloud")
          ? tr("wizard.goals.files.useNextcloud")
          : undefined,
      alternative: "nextcloud",
    };
  }
  const alternative = conflict === "dev-app" ? "forgejo" : "nextcloud";
  const role = view.capabilities?.find(
    (module) => module.id === "node-role",
  )?.alternative;
  return {
    keep: app && canChoose("backend", app) ? name(app) : undefined,
    change:
      conflict === "mail-role"
        ? role?.id === "stalwart" && role.realization === "install"
          ? role.name
          : undefined
        : canChoose("backend", alternative)
          ? name(alternative)
          : undefined,
    alternative,
  };
}

/** A real click supersedes the earlier spelling of that exact decision,
 * even when a submitted draft has otherwise been left untouched. */
export function chooseApplication(
  config: GoalsSlice,
  goal: string,
  view: UseCaseCatalogView | undefined,
  app: string,
  next: Answers,
) {
  const modules = { ...config.useCaseCapabilities?.[goal] };
  const picker = view && pickerCapability(goal, view);
  if (picker) {
    delete modules[picker.id];
    delete next["tool-" + picker.id];
  }
  if (goal === "ai") {
    modules.chat = app === "anythingllm" ? "anythingllm" : "open-webui";
    delete next["tool-chat"];
  }
  if (goal === "mail" && (app === "snappymail" || app === "roundcube")) {
    if (modules["node-role"] === "stalwart") next["tool-node-role"] = [];
    else if (next["tool-node-role"]?.length !== 0)
      delete next["tool-node-role"];
    delete modules["node-role"];
  }
  replaceCapabilities(config, goal, modules);
  next.backend = [app];
}

/** An unselected add-on has no tool. Keep unrelated prior wishes and
 * clear just the toggle or tool that the guide has replaced. */
export function storeModules(
  config: GoalsSlice,
  goal: string,
  view: UseCaseCatalogView,
  selected: Record<string, string>,
  next: Answers,
  asked: Answers,
) {
  const values = { ...config.useCaseSettings?.[goal] };
  for (const setting of view.settings) {
    const module = addOnCapability(view, setting);
    if (!module || !(module.id in selected)) continue;
    delete values[setting.id];
    if (next.extras?.includes(setting.id)) {
      next.extras = next.extras.filter((item) => item !== setting.id);
      if (!next.extras.length) delete next.extras;
    }
    const tool = "tool-" + module.id;
    if (selected[module.id] === "off" && !(tool in asked)) delete next[tool];
    const bundle = view.bundles?.find((item) =>
      item.defaults.includes(module.id),
    );
    if (bundle && asked.bundles && !asked.bundles.includes(bundle.id)) {
      delete next["bundle-" + bundle.id];
      for (const id of bundle.capabilities) {
        if (selected[id] === "off" && !("tool-" + id in asked))
          delete next["tool-" + id];
      }
    }
  }
  replaceSettings(config, goal, values);
  replaceCapabilities(config, goal, selected);
}

/** The catalog defaults to Roundcube when no client has been chosen.
 * Neither that default nor an unrelated edit is a withdrawal. */
export function storeMailRole(
  config: GoalsSlice,
  selected: Record<string, string>,
  next: Answers,
) {
  const previous = config.useCaseCapabilities?.mail?.["node-role"];
  const withdrew =
    config.useCaseSetupAnswers?.mail?.["tool-node-role"]?.length === 0;
  if (selected["node-role"] === "stalwart") {
    if (config.useCaseSettings?.mail?.backend === "roundcube")
      withdrawMailClient(config, next);
    return;
  }
  if (selected["node-role"] !== "roundcube") return;
  delete selected["node-role"];
  if (previous === "stalwart" || withdrew) next["tool-node-role"] = [];
  else delete next["tool-node-role"];
  if (previous === "stalwart") {
    next.backend = ["roundcube"];
    return "roundcube";
  }
}
