import type {
  UseCaseSetupChoice,
  UseCaseSetupFlow,
  UseCaseSetupQuestion,
} from "@kombiverselabs/ui/usecase";
import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import type { GoalsSlice } from "#lib/creation/core/slices.js";
import { tr } from "#lib/i18n.svelte.js";

export const SMART_HOME_HA_TOGGLES = [
  "lan-discovery",
  "matter-server",
  "mqtt-broker",
  "esphome",
  "zigbee-bridge",
  "device-passthrough",
  "kombify-notify",
] as const;

export function hasHomeAssistantOnlySettings(
  values: Record<string, string | boolean> | undefined,
): boolean {
  if (!values) return false;
  if (values["operating-form"] === "haos") return true;
  if (values["instance-origin"] === "existing") return true;
  return SMART_HOME_HA_TOGGLES.some((id) => values[id] === true);
}

/** The setting that says whether Home Assistant is set up anew. */
export const ORIGIN = "instance-origin";

/** The person's own answer; a catalog default never counts as one. */
export function smartHomeOrigin(
  values: Record<string, string | boolean> | undefined,
): "new" | "existing" | undefined {
  const origin = values?.[ORIGIN];
  return origin === "new" || origin === "existing" ? origin : undefined;
}

/**
 * Smart Home is wanted, but nobody said yet whether Home Assistant is already
 * there. Without an answer the server installs nothing for it, so creation asks
 * first. A release that cannot ask, and openHAB, have nothing to wait for.
 */
export function smartHomeOriginOpen(
  config: GoalsSlice,
  view: UseCaseCatalogView | undefined,
): boolean {
  const values = config.useCaseSettings?.["smart-home"];
  return Boolean(
    config.goals?.["smart-home"] &&
    values?.backend !== "openhab" &&
    view?.settings.some((setting) => setting.id === ORIGIN) &&
    !smartHomeOrigin(values),
  );
}

/**
 * The catalog names "new" as its default. Without it the shared guide neither
 * answers for the person nor drops their explicit "new" as already in effect.
 */
export function withoutOriginDefault(
  view: UseCaseCatalogView,
): UseCaseCatalogView {
  return {
    ...view,
    settings: view.settings.map((setting) =>
      setting.id === ORIGIN
        ? // Absent, not empty: taking an answer back has to clear the setting.
          { ...setting, default: undefined as unknown as string }
        : setting,
    ),
  };
}

/** The rest of the guide once the origin, asked beside it, is "new". */
export function flowForNewHomeAssistant(
  flow: UseCaseSetupFlow,
): UseCaseSetupFlow {
  return {
    ...flow,
    base: {
      ...flow.base,
      settings: { ...flow.base.settings, [ORIGIN]: "new" },
    },
    questions: flow.questions
      .filter((question) => question.id !== ORIGIN)
      .map((question) => ({
        ...question,
        when: question.when?.filter((entry) => entry.question !== ORIGIN),
      })),
  };
}

/**
 * Smart Home distinguishes checking an existing Home Assistant (via the
 * dedicated /services/existing review page, never silent takeover) from
 * setting up a new instance, and surfaces only consent- or package-bearing
 * device integrations on the main path. openHAB skips Home Assistant-only
 * questions cleanly.
 */
export function buildSmartHomeFlow(
  view: UseCaseCatalogView,
  backendId: string | undefined,
  baseFlow: UseCaseSetupFlow | undefined,
): UseCaseSetupFlow | undefined {
  if (!baseFlow || backendId === "openhab") return undefined;

  const existing = new Map(
    baseFlow.questions.map((question) => [question.id, question]),
  );
  const questions: UseCaseSetupQuestion[] = [];

  // Step 1 (level 1): existing Home Assistant vs new installation.
  // Nothing is preselected or recommended; only the person can know.
  const origin = existing.get(ORIGIN);
  if (origin) {
    questions.push({
      ...origin,
      default: "",
      level: 1,
      step: tr("wizard.goals.smartHome.stepOrigin"),
      help: tr("wizard.goals.smartHome.originHelp"),
      choices: origin.choices.map((choice) => ({
        ...choice,
        recommended: false,
        ...(choice.id === "existing"
          ? { description: tr("wizard.goals.smartHome.existingNote") }
          : choice.id === "new"
            ? { tools: ["home-assistant"] }
            : {}),
      })),
    });
  }

  // Step 2 (level 1, only for a new Home Assistant): key device integrations.
  const deviceIds = [
    "lan-discovery",
    "matter-server",
    "mqtt-broker",
    "esphome",
    "zigbee-bridge",
  ] as const;
  const deviceChoices: UseCaseSetupChoice[] = [];
  for (const id of deviceIds) {
    const setting = view.settings.find((item) => item.id === id);
    if (!setting) continue;
    const addon = setting.workloadRef
      ? view.addOns?.find((item) => item.id === setting.workloadRef)
      : undefined;
    const note =
      id === "lan-discovery"
        ? tr("wizard.goals.smartHome.lanConsent")
        : id === "matter-server"
          ? tr("wizard.goals.smartHome.matterRequiresLan")
          : id === "zigbee-bridge"
            ? tr("wizard.goals.smartHome.zigbeeRequiresUsb")
            : setting.help;
    deviceChoices.push({
      id: setting.id,
      label: setting.name,
      description: note,
      recommended: setting.default === true,
      tools: addon?.defaultAlternative ? [addon.defaultAlternative] : undefined,
      realization: setting.realization,
      effect: { settings: { [setting.id]: true } },
    });
  }
  const whenNew = origin ? [{ question: ORIGIN, anyOf: ["new"] }] : undefined;
  if (deviceChoices.length) {
    questions.push({
      id: "extras",
      level: 1,
      step: tr("wizard.goals.smartHome.stepDevices"),
      title: tr("wizard.goals.smartHome.devicesTitle"),
      help: tr("wizard.goals.smartHome.devicesHelp"),
      kind: "multi",
      default: deviceChoices
        .filter((choice) => choice.recommended)
        .map((choice) => choice.id),
      when: whenNew,
      choices: deviceChoices,
    });
  }

  // Progressive disclosure (level 3-4): operating form, USB passthrough,
  // notifications and sizing.
  const operating = existing.get("operating-form");
  if (operating) {
    questions.push({
      ...operating,
      level: 3,
      when: whenNew,
      choices: operating.choices.map((choice) =>
        choice.id === "haos"
          ? {
              ...choice,
              description: [
                choice.description,
                tr("wizard.goals.smartHome.haosRequiresVm"),
              ]
                .filter(Boolean)
                .join(" · "),
            }
          : choice,
      ),
    });
  }

  const extraDetailIds = ["device-passthrough", "kombify-notify"] as const;
  const detailChoices: UseCaseSetupChoice[] = [];
  for (const id of extraDetailIds) {
    const setting = view.settings.find((item) => item.id === id);
    if (!setting) continue;
    detailChoices.push({
      id: setting.id,
      label: setting.name,
      description:
        id === "device-passthrough"
          ? tr("wizard.goals.smartHome.usbConsent")
          : setting.help,
      recommended: setting.default === true,
      realization: setting.realization,
      effect: { settings: { [setting.id]: true } },
    });
  }
  if (detailChoices.length) {
    questions.push({
      id: "extras-2",
      level: 3,
      step: tr("wizard.goals.smartHome.stepAdvanced"),
      title: tr("wizard.goals.smartHome.advancedTitle"),
      kind: "multi",
      default: detailChoices
        .filter((choice) => choice.recommended)
        .map((choice) => choice.id),
      when: whenNew,
      choices: detailChoices,
    });
  }

  const profile = existing.get("profile");
  if (profile) questions.push({ ...profile, level: 4, when: whenNew });

  return {
    useCase: "smart-home",
    base: baseFlow.base,
    questions,
  };
}

/**
 * Mail distinguishes reading an existing mailbox in the browser from
 * operating a dedicated Stalwart mail server with its own Cloud host,
 * domain and DNS verification.
 */
export function refineMailQuestion(
  question: UseCaseSetupQuestion,
  view: UseCaseCatalogView | undefined,
  backendId: string | undefined,
) {
  if (question.id !== "tool-node-role") return;
  question.level = 1;
  question.step = tr("wizard.goals.mail.stepRole");
  question.title = tr("wizard.goals.mail.roleTitle");
  question.help = tr("wizard.goals.mail.roleHelp");
  const client = view?.components.find((app) => app.id === backendId);
  const snappymail = backendId === "snappymail";
  for (const choice of question.choices) {
    if (choice.id === "roundcube") {
      if (snappymail && client) {
        choice.label = client.name;
        choice.tools = [client.id];
      }
      choice.description = tr("wizard.goals.mail.existingMailboxNote");
    } else if (choice.id === "stalwart") {
      choice.description = tr("wizard.goals.mail.dedicatedServerNote");
      if (snappymail) {
        choice.disabledReason = tr("wizard.goals.mail.clientOnly");
      }
    }
  }
}
