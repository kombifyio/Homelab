import { tick } from "svelte";
import {
  experienceLevel,
  setupChanges,
  useCaseSetupLabels,
  type SetupHardwareHints,
  type UseCaseSetupAnswers,
  type UseCaseSetupResult,
} from "@kombiverselabs/ui/usecase";
import type { SelfDisclosureExperience } from "#lib/api/operatorProfile.js";
import type { DetectedExistingApp } from "#lib/api/unifier.js";
import type {
  UseCaseCatalogComponent,
  UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import type { GoalsSlice } from "#lib/creation/core/index.js";
import { getLocale, tr } from "#lib/i18n.svelte.js";
import {
  backendChoices,
  selectedBackend,
  supportsCreationChoice,
  type CreationGoal,
} from "#lib/wizard/creationGoals.js";
import { appWords } from "#lib/wizard/creationGoalText.js";
import type { GoalConfigKey } from "#lib/wizard/index.js";
import type { WorkloadBootstrapLevel } from "#lib/wizard/types.js";
import {
  TEMPLATE_ANSWER,
  type UseCaseTemplate,
} from "#lib/wizard/useCaseOnboarding.js";
import {
  INHERIT,
  normalizeSetupAnswersRecord,
} from "./goal-card-helpers.js";
import { IMMICH_EXTRAS, reconcileSetupDecisions, replaceCapabilities, replaceSettings, setupConflict } from "#lib/wizard/setup-decisions.js";
import { photoAnswers, photoStartAnswers, photoTemplateSettings } from "./photo-setup.js";
import {
  hasHomeAssistantOnlySettings,
  ORIGIN,
  SMART_HOME_HA_TOGGLES,
} from "./smart-home-mail-setup.js";
import { withdrawMailClient } from "#lib/wizard/saved-setup.js";
import { chooseApplication, conflictChoices, recommendedChoice, storeMailRole, storeModules } from "./setup-actions.js";
import { goalSetup } from "./setup-flow.js";

export interface ServiceInfoTarget {
  component: UseCaseCatalogComponent;
  trigger: HTMLButtonElement;
}

export interface GoalCardControllerOptions {
  getCard: () => CreationGoal;
  getConfig: () => GoalsSlice;
  getRuntimeCatalog: () => Map<string, UseCaseCatalogView>;
  getReviewMode: () => boolean;
  getHardware: () => SetupHardwareHints;
  getDetectedExistingApps: () => DetectedExistingApp[];
  getSmartHomeExistingConflict?: () => boolean;
  getExperienceLevel: () => SelfDisclosureExperience | null;
  getWithoutAccount: () => boolean;
  onGoalChange: (goal: GoalConfigKey, value: boolean) => void;
  onSettingChange: (
    goal: GoalConfigKey,
    setting: string,
    value: string | boolean,
  ) => void;
  onComplete: () => void;
}

export function createGoalCardController(options: GoalCardControllerOptions) {
  let advancedOpen = $state(false);
  let serviceInfo = $state<ServiceInfoTarget | null>(null);

  const view = $derived(
    options.getReviewMode()
      ? options.getCard().catalog
      : options.getRuntimeCatalog().get(options.getCard().id),
  );
  const setup = $derived.by(() => {
    const card = options.getCard();
    return goalSetup(
      card,
      options.getConfig(),
      view,
      options.getHardware(),
      options.getWithoutAccount(),
    );
  });
  const recommendation = $derived(
    view && recommendedChoice(
      options.getCard(), options.getConfig(), view,
      options.getHardware(), options.getWithoutAccount(),
    ),
  );
  const hasChoices = $derived.by(() => {
    const config = options.getConfig();
    const id = options.getCard().id;
    return !!config.workloadBootstrapLevels?.[id] ||
      [config.useCaseSettings?.[id], config.useCaseCapabilities?.[id], config.useCaseSetupAnswers?.[id]]
        .some((entry) => entry && Object.keys(entry).length > 0);
  });
  const {
    title, catalogView, values, onboarding, declaredFirstSteps, backendId, chosenTemplate, flow,
  } = $derived(setup);
  const selected = $derived.by(() => {
    const card = options.getCard();
    return (
      !!card.question &&
      options.getConfig().goals?.[card.question.configKey] === true
    );
  });
  /** How many steps the person sees follows the detail level they chose in
   * the kombify Cloud account setup; every other step keeps its
   * recommendation and opens under the setup's "More settings". */
  const level = $derived(experienceLevel(options.getExperienceLevel()));
  const setupLabels = $derived({
    ...useCaseSetupLabels(getLocale()),
    more: (count: number) =>
      tr("wizard.result.technical", { count: String(count) }),
    reviewHint: tr("wizard.result.reviewHint"),
    recordedHint: tr("wizard.result.recordedHint"),
    useRecommended: tr("wizard.goals.configure.review"),
    apply: tr("wizard.result.apply"),
  });
  const chosen = $derived(
    selectedBackend(view ?? options.getCard().catalog, values.backend),
  );
  const notInRelease = $derived(
    !options.getReviewMode() &&
      options.getRuntimeCatalog().get(options.getCard().id)?.deliverable === false,
  );
  const matchingExistingApps = $derived.by(() => {
    const cardId = options.getCard().id;
    return options
      .getDetectedExistingApps()
      .filter(
        (app) =>
          app.spectrum_tier === "first_class" && app.use_case_slug === cardId,
      );
  });
  /** Guided cards already render their choice/toggle settings in the flow;
   * flowless cards (Vault, Games) keep non-backend preferences in the
   * collapsed technical drawer below the result. */
  const choiceSettings = $derived(
    flow
      ? (catalogView?.settings ?? [])
          .filter((setting) => setting.kind !== "text")
          .map((setting) => setting.id)
      : ["backend"],
  );
  const hasTextSettings = $derived(
    catalogView?.deliverable !== false &&
      (catalogView?.settings ?? []).some(
        (setting) => !choiceSettings.includes(setting.id),
      ),
  );
  // -- setup depth of this use case (ADR-0055 bootstrap levels) -------------
  // The stack default unless the person picks another; only that pick is
  // stored. A bare kit sets nothing up, so there is nothing to choose.
  const ownLevel = $derived(
    options.getConfig().workloadBootstrapLevels?.[options.getCard().id],
  );
  const backendComponents = $derived.by(() => {
    const card = options.getCard();
    return backendChoices(card.catalog).map((component) =>
      appWords(card.id, component),
    );
  });

  function canChoose(setting: string, value?: string | boolean): boolean {
    const card = options.getCard();
    return (
      options.getReviewMode() ||
      supportsCreationChoice(
        options.getRuntimeCatalog().get(card.id),
        setting,
        value,
      )
    );
  }

  const disabledBackendIds = $derived(
    backendChoices(options.getCard().catalog)
      .filter((component) => !canChoose("backend", component.id))
      .map((component) => component.id),
  );

  const conflict = $derived(setupConflict(options.getConfig(), options.getCard().id));
  const affectedExtras = $derived(
    conflict === "photos-extras"
      ? IMMICH_EXTRAS.filter((id) => values[id] === true)
          .map((id) => tr(`wizard.catalog.photos.${id}.title`))
      : [],
  );
  const conflictOptions = $derived(
    conflictChoices(conflict, backendId, catalogView, options.getCard().availability === "available",
      canChoose, options.getConfig().useCaseSetupAnswers?.photos?.backend?.[0]),
  );

  function resolveConflict(changeApp: boolean) {
    const card = options.getCard();
    const allowed = changeApp ? conflictOptions.change : conflictOptions.keep;
    if (!card.question || !conflict || !allowed || !catalogView) return;
    if (conflict === "photos-extras") {
      const previous = conflictOptions.alternative;
      if (!changeApp && previous) {
        const stored = options.getConfig().useCaseSetupAnswers?.photos;
        // An older draft can contain Ente plus incompatible extras with
        // no Immich choice to restore. This is a genuine app switch.
        if (stored?.backend?.[0] !== previous) return choose(previous);
        // No starter or reminder was changed by the pending request.
        options.onSettingChange(card.question.configKey, "backend", previous);
      } else if (changeApp) {
        const start = onboarding.templates.find((entry) => entry.alternative === "ente-photos");
        const next = photoStart("ente-photos", start);
        for (const id of IMMICH_EXTRAS)
          if (values[id] === true) options.onSettingChange(card.question.configKey, id, false);
        keepSetupAnswers(next);
      }
      options.onGoalChange(card.question.configKey, true);
      return;
    }
    if (conflict === "ai-chat") {
      choose(changeApp ? "anythingllm" : "ollama");
      return;
    }
    if (conflict === "ai-documents") {
      const config = options.getConfig();
      const next = { ...config.useCaseSetupAnswers?.ai };
      if (!changeApp) {
        options.onSettingChange(card.question.configKey, "backend", "ollama");
        const modules = {
          ...config.useCaseCapabilities?.ai,
          chat: "open-webui",
        };
        storeModules(config, card.id, catalogView, modules, next, next);
        next.backend = ["ollama"];
      } else {
        options.onSettingChange(
          card.question.configKey,
          "backend",
          "anythingllm",
        );
        if (next["ai-extras"]) {
          next["ai-extras"] = next["ai-extras"].filter(
            (id) => id !== "document-parsing",
          );
        }
        delete next["tool-document-parsing"];
        const modules = {
          ...config.useCaseCapabilities?.ai,
          chat: "anythingllm",
          "document-parsing": "off",
        };
        storeModules(config, card.id, catalogView, modules, next, next);
        next.backend = ["anythingllm"];
      }
      keepSetupAnswers(next);
      options.onGoalChange(card.question.configKey, true);
      return;
    }
    if (conflict === "dev-runner") {
      const config = options.getConfig();
      const next = { ...config.useCaseSetupAnswers?.dev };
      if (!changeApp) {
        options.onSettingChange(card.question.configKey, "backend", "forgejo");
        next.backend = ["forgejo"];
      } else {
        options.onSettingChange(card.question.configKey, "backend", "gitea");
        next["tool-ci-workflows"] = ["woodpecker"];
        const modules = {
          ...config.useCaseCapabilities?.dev,
          "ci-workflows": "woodpecker",
        };
        storeModules(config, card.id, catalogView, modules, next, next);
        next.backend = ["gitea"];
      }
      keepSetupAnswers(next);
      options.onGoalChange(card.question.configKey, true);
      return;
    }
    if (conflict === "smart-home-matter") {
      if (changeApp) {
        options.onSettingChange(card.question.configKey, "lan-discovery", true);
      } else {
        options.onSettingChange(
          card.question.configKey,
          "matter-server",
          false,
        );
      }
      options.onGoalChange(card.question.configKey, true);
      return;
    }
    if (conflict === "smart-home-openhab") {
      if (!changeApp) {
        options.onSettingChange(
          card.question.configKey,
          "backend",
          "home-assistant",
        );
      } else {
        for (const toggle of SMART_HOME_HA_TOGGLES) {
          if (values[toggle] === true) {
            options.onSettingChange(card.question.configKey, toggle, false);
          }
        }
        if (values["operating-form"] === "haos") {
          options.onSettingChange(
            card.question.configKey,
            "operating-form",
            "container",
          );
        }
        // Going back to Home Assistant asks again: "new" is never assumed.
        const config = options.getConfig();
        replaceSettings(config, card.id, {
          ...config.useCaseSettings?.[card.id],
          [ORIGIN]: undefined,
        });
        options.onSettingChange(card.question.configKey, "backend", "openhab");
      }
      options.onGoalChange(card.question.configKey, true);
      return;
    }
    if (conflict === "dev-ai") {
      if (changeApp) {
        options.onGoalChange("ai", true);
        options.onGoalChange(card.question.configKey, true);
        return;
      }
      const config = options.getConfig();
      const next = { ...config.useCaseSetupAnswers?.dev };
      if (next["dev-extras"]) {
        next["dev-extras"] = next["dev-extras"].filter(
          (id) => id !== "agent-harness",
        );
      }
      delete next["tool-agent-harness"];
      const modules = {
        ...config.useCaseCapabilities?.dev,
        "agent-harness": "off",
      };
      storeModules(config, card.id, catalogView, modules, next, next);
      keepSetupAnswers(next);
      options.onGoalChange(card.question.configKey, true);
      return;
    }
    if (conflict === "files-app" || conflict === "dev-app" ||
        (conflict === "files-office" && changeApp) || (conflict === "mail-role" && !changeApp)) {
      const app = changeApp ? conflictOptions.alternative : backendId;
      if (app) choose(app);
      return;
    }
    const config = options.getConfig();
    const next = { ...config.useCaseSetupAnswers?.[card.id] };
    if (conflict === "files-office") {
      if (next.capabilities)
        next.capabilities = next.capabilities.filter((id) => id !== "office");
      const modules = { ...config.useCaseCapabilities?.files, office: "off" };
      storeModules(config, card.id, catalogView, modules, next, next);
    } else {
      next["tool-node-role"] = ["stalwart"];
      withdrawMailClient(config, next);
    }
    keepSetupAnswers(next);
    reconcileSetupDecisions(config, new Map([[card.id, catalogView]]));
    options.onGoalChange(card.question.configKey, true);
  }

  // Explain the prerequisite at the picker, not as release unavailability.
  const appLock = $derived.by(() => {
    const id = options.getCard().id;
    const selected = options.getConfig().useCaseCapabilities?.[id];
    if (id === "files" && backendId === "nextcloud" && selected?.office === "euro-office")
      return tr("wizard.goals.files.changeStorage");
    if (id === "mail" && !conflict && selected?.["node-role"] === "stalwart")
      return tr("wizard.goals.mail.serverOnly");
    return undefined;
  });

  function answers(): UseCaseSetupAnswers {
    return setup.answers;
  }

  function keepSetupAnswers(next: UseCaseSetupAnswers): void {
    const config = options.getConfig();
    const card = options.getCard();
    config.useCaseSetupAnswers = {
      ...config.useCaseSetupAnswers,
      [card.id]: normalizeSetupAnswersRecord(next),
    };
  }

  const selectedTemplate = $derived(onboarding.templates.find((entry) => entry.id === chosenTemplate));

  function photoStart(app: string, template?: UseCaseTemplate) {
    const stored = options.getConfig().useCaseSetupAnswers?.photos;
    // A pending switch changes the setting, but the reminders still
    // belong to the previous library until the person confirms.
    const previous = conflict === "photos-extras"
      ? onboarding.templates.find((entry) =>
          entry.id === stored?.[TEMPLATE_ANSWER]?.[0] &&
          entry.alternative === stored?.backend?.[0])
      : selectedTemplate;
    return photoStartAnswers(photoAnswers(stored, flow, previous?.id ?? ""),
      declaredFirstSteps, app, template, previous);
  }

  function choose(id: string, template?: UseCaseTemplate): void {
    const card = options.getCard();
    if (!card.question || card.availability !== "available") return;
    if (!canChoose("backend", id) || (appLock && id !== backendId)) return;
    if (
      card.id === "ai" &&
      id === "anythingllm" &&
      options.getConfig().useCaseCapabilities?.ai?.["document-parsing"] &&
      options.getConfig().useCaseCapabilities?.ai?.["document-parsing"] !==
        "off"
    ) {
      const stored = options.getConfig().useCaseSetupAnswers?.ai;
      if (backendId && backendId !== id && stored?.backend?.[0] !== backendId)
        keepSetupAnswers({ ...stored, backend: [backendId] });
      options.onSettingChange(card.question.configKey, "backend", id);
      return;
    }
    if (
      card.id === "dev" &&
      id === "gitea" &&
      options.getConfig().useCaseCapabilities?.dev?.["ci-workflows"] ===
        "forgejo-runner"
    ) {
      options.onSettingChange(card.question.configKey, "backend", id);
      return;
    }
    if (
      card.id === "smart-home" &&
      id === "openhab" &&
      hasHomeAssistantOnlySettings(values)
    ) {
      options.onSettingChange(card.question.configKey, "backend", id);
      return;
    }
    if (card.id === "photos" && id === "ente-photos" &&
        IMMICH_EXTRAS.some((extra) => values[extra] === true)) {
      // The settings drive validation. Keep the prior app and its answers
      // intact across a draft restore until this decision is settled.
      const stored = options.getConfig().useCaseSetupAnswers?.photos;
      if (backendId && backendId !== id && stored?.backend?.[0] !== backendId)
        keepSetupAnswers({ ...stored, backend: [backendId] });
      options.onSettingChange(card.question.configKey, "backend", id);
      return;
    }
    const resolving = Boolean(conflict);
    const next = card.id === "photos"
      ? photoStart(id, template)
      : normalizeSetupAnswersRecord(answers());
    chooseApplication(options.getConfig(), card.id, catalogView, id, next);
    options.onSettingChange(card.question.configKey, "backend", id);
    keepSetupAnswers(next);
    if (resolving && catalogView)
      reconcileSetupDecisions(options.getConfig(), new Map([[card.id, catalogView]]));
    options.onGoalChange(card.question.configKey, true);
  }

  /** Photo starters suggest local settings. Neither an invitation nor
   * public access can be granted by choosing one. */
  function applyTemplate(template: UseCaseTemplate): void {
    const card = options.getCard();
    if (card.id !== "photos" || !catalogView || !card.question ||
        card.availability !== "available" || !onboarding.templates.includes(template)) return;
    if (!canChoose("backend", template.alternative)) return;
    if (template.alternative !== "ente-photos") {
      for (const [id, value] of photoTemplateSettings(catalogView, values, template, selectedTemplate))
        if (canChoose(id, value)) options.onSettingChange(card.question.configKey, id, value);
    }
    choose(template.alternative, template);
  }

  /** A choice counts as soon as it is made: the page's own "Next" leads on
   * without the last step of this setup. */
  function storeSetup(result: UseCaseSetupResult): void {
    const card = options.getCard();
    if (!card.question) return;
    const config = options.getConfig();
    const changes = setupChanges(catalogView, result, values);
    for (const [id, value] of changes.settings)
      if (canChoose(id, value))
        options.onSettingChange(card.question.configKey, id, value);
    if (
      card.id === "smart-home" &&
      options.getSmartHomeExistingConflict?.() &&
      result.selection.settings[ORIGIN] === "new" &&
      !changes.settings.some(([id]) => id === ORIGIN) &&
      canChoose(ORIGIN, "new")
    ) {
      options.onSettingChange(card.question.configKey, ORIGIN, "new");
    }
    const next = normalizeSetupAnswersRecord({ ...answers(), ...changes.answers });
    if (catalogView?.capabilities?.length) {
      if (card.id === "mail") {
        const client = storeMailRole(config, changes.capabilities, next);
        if (client && canChoose("backend", client))
          options.onSettingChange(card.question.configKey, "backend", client);
      }
      storeModules(config, card.id, catalogView, changes.capabilities, next, changes.answers);
    }
    keepSetupAnswers(next);
  }

  /** Confirming an existing draft keeps its choices, including for cards
   * without a guide. Explicit defaults replace only this use case. */
  function applySetup(result?: UseCaseSetupResult): void {
    const card = options.getCard();
    if (!card.question || !view || conflict) return;
    if (result) storeSetup(result);
    options.onGoalChange(card.question.configKey, true);
    if (!conflict) options.onComplete();
  }

  function applyRecommendation(): void {
    const choice = recommendation;
    if (!choice) return;
    const config = options.getConfig();
    const { id } = options.getCard();
    replaceSettings(config, id, choice.settings);
    replaceCapabilities(config, id, choice.capabilities);
    keepSetupAnswers(choice.answers);
    chooseLevel(INHERIT);
    applySetup();
  }

  function chooseLevel(value: string): void {
    const config = options.getConfig();
    const card = options.getCard();
    const next = { ...config.workloadBootstrapLevels };
    if (value === INHERIT) delete next[card.id];
    else next[card.id] = value as WorkloadBootstrapLevel;
    config.workloadBootstrapLevels = next;
  }

  function toggleGoal(next: boolean): void {
    const card = options.getCard();
    if (card.question) options.onGoalChange(card.question.configKey, next);
  }

  function changeSetting(id: string, value: string | boolean): void {
    const card = options.getCard();
    if (card.question)
      options.onSettingChange(card.question.configKey, id, value);
  }

  async function closeServiceInfo(): Promise<void> {
    const trigger = serviceInfo?.trigger;
    serviceInfo = null;
    await tick();
    trigger?.focus();
  }

  return {
    get advancedOpen() { return advancedOpen; },
    get serviceInfo() { return serviceInfo; },
    get title() { return title; },
    get setup() { return setup; },
    get hasChoices() { return hasChoices; },
    get canRecommend() { return !!recommendation; },
    get selected() { return selected; },
    get values() { return values; },
    get catalogView() { return catalogView; },
    get onboarding() { return onboarding; },
    get chosenTemplate() { return chosenTemplate; },
    get flow() { return flow; },
    get level() { return level; },
    get setupLabels() { return setupLabels; },
    get chosen() { return chosen; },
    get notInRelease() { return notInRelease; },
    get matchingExistingApps() { return matchingExistingApps; },
    get choiceSettings() { return choiceSettings; },
    get hasTextSettings() { return hasTextSettings; },
    get ownLevel() { return ownLevel; },
    get backendComponents() { return backendComponents; },
    get disabledBackendIds() { return disabledBackendIds; },
    get appLock() { return appLock; },
    get conflict() { return conflict; },
    get affectedExtras() { return affectedExtras; },
    get conflictOptions() { return conflictOptions; },
    resolveConflict,
    canChoose,
    answers,
    choose,
    applyTemplate,
    storeSetup,
    applySetup,
    applyRecommendation,
    chooseLevel,
    toggleGoal,
    changeSetting,
    setAdvancedOpen: (open: boolean) => { advancedOpen = open; },
    openServiceInfo: (
      component: UseCaseCatalogComponent,
      trigger: HTMLButtonElement,
    ) => { serviceInfo = { component, trigger }; },
    closeServiceInfo,
    chooseServiceFromSheet: (id: string) => {
      choose(id);
      void closeServiceInfo();
    },
  };
}
