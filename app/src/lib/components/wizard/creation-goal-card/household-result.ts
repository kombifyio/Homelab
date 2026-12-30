import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import { useCaseCopyText } from "@kombiverselabs/ui/usecase";
import { getLocale, tr } from "#lib/i18n.svelte.js";
import { aiHardwareNotice } from "./ai-dev-setup.js";
import type { GoalSetup } from "./setup-flow.js";
import { ORIGIN, smartHomeOrigin } from "./smart-home-mail-setup.js";

/** Only a local example or an explicitly chosen extra, never execution
 * evidence. The release owns the default application of each add-on. */
export function chosenExtras(
  view: UseCaseCatalogView | undefined,
  values: GoalSetup["values"],
) {
  return (
    view?.settings.flatMap((setting) => {
      if (
        setting.kind !== "toggle" ||
        setting.realization !== "install" ||
        !setting.workloadRef ||
        values[setting.id] !== true
      )
        return [];
      const extra = view.addOns?.find(
        (item) => item.id === setting.workloadRef,
      );
      return extra?.defaultAlternative ? [extra.defaultAlternative] : [];
    }) ?? []
  );
}

/** Household language for the actual draft. The plan status, release
 * app list and access decision are shown separately in both hosts. */
export function householdResult(
  goal: string,
  draft: GoalSetup,
  changingApp: boolean,
) {
  const { backendId, values, changes, onboarding, chosenTemplate, hardware } =
    draft;
  if (goal === "files") {
    const archive = changes?.capabilities.archive;
    const editing = changes?.capabilities.office === "euro-office";
    const wish = backendId === "paperwork";
    const tasks = [
      wish
        ? tr("wizard.goals.files.wishTitle")
        : tr("wizard.goals.files.store"),
      ...(editing ? [tr("wizard.catalog.files.module.office.title")] : []),
      ...(archive && archive !== "off"
        ? [tr("wizard.catalog.files.module.archive.title")]
        : []),
    ];
    return {
      title: tasks.join(" · "),
      next: [
        ...(wish
          ? [tr("wizard.goals.files.wish")]
          : [tr("wizard.result.testFile")]),
        ...(editing ? [tr("wizard.result.tryOffice")] : []),
        ...(archive && archive !== "off"
          ? [tr("wizard.result.tryArchive")]
          : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access: tr("wizard.result.sharing"),
    };
  }
  if (goal === "photos") {
    const start = onboarding.templates.find(
      (choice) => choice.id === chosenTemplate,
    );
    const title =
      backendId === "immich-lite"
        ? tr("wizard.goals.photos.small")
        : backendId === "ente-photos"
          ? tr("wizard.catalog.photos.template.private-encrypted.title")
          : start
            ? useCaseCopyText(start.label, getLocale())
            : tr("wizard.goals.photos.library");
    return {
      title,
      next: [
        ...(backendId === "ente-photos" ? [tr("wizard.result.ente")] : []),
        backendId === "immich-lite"
          ? tr("wizard.result.tryLite")
          : tr("wizard.result.testPhoto"),
        ...(values.kiosk === true ? [tr("wizard.result.frame")] : []),
        ...(values["power-tools"] === true
          ? [tr("wizard.result.organize")]
          : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access:
        values["public-sharing"] === true
          ? tr("wizard.result.links")
          : tr("wizard.result.sharing"),
    };
  }
  if (goal === "media") {
    const player = backendId === "emby" ? "Emby" : "Jellyfin";
    const music = values["music-server"] === true;
    const books = values.audiobooks === true;
    const parts = [
      tr("wizard.goals.media.resultPlayer", { app: player }),
      ...(music ? [tr("wizard.catalog.media.music-server.title")] : []),
      ...(books ? [tr("wizard.catalog.media.audiobooks.title")] : []),
    ];
    return {
      title: parts.join(" · "),
      next: [
        tr("wizard.goals.media.nextLibrary", { app: player }),
        ...(music ? [tr("wizard.goals.media.nextMusic")] : []),
        ...(books ? [tr("wizard.goals.media.nextBooks")] : []),
        ...(values["hardware-transcoding"] &&
        values["hardware-transcoding"] !== "off"
          ? [tr("wizard.goals.media.nextTranscoding")]
          : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access: tr("wizard.result.sharing"),
    };
  }
  if (goal === "vault") {
    const isTeam = backendId === "passbolt";
    const openSignups = values["open-signups"] === true;
    return {
      title: tr(
        isTeam
          ? "wizard.goals.vault.resultTeam"
          : "wizard.goals.vault.resultPersonal",
      ),
      next: [
        tr(
          isTeam
            ? "wizard.goals.vault.nextTeam"
            : "wizard.goals.vault.nextPersonal",
        ),
        ...(openSignups ? [tr("wizard.goals.vault.nextSignupRecorded")] : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access: tr(
        isTeam
          ? "wizard.goals.vault.accessTeam"
          : "wizard.goals.vault.accessPersonal",
      ),
    };
  }
  if (goal === "game") {
    const panel = backendId === "pterodactyl" ? "Pterodactyl" : "Calagopus Panel";
    return {
      title: tr("wizard.goals.game.resultPanel", { app: panel }),
      next: [
        tr("wizard.goals.game.nextServer", { app: panel }),
        ...(values.edition ? [tr("wizard.goals.game.nextEditionRecorded")] : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access: tr("wizard.result.sharing"),
    };
  }
  if (goal === "marketplace") {
    return {
      title: tr("wizard.goals.marketplace.resultCoolify"),
      next: [
        tr("wizard.goals.marketplace.nextDeploy"),
        tr("wizard.goals.marketplace.nextPermissions"),
        tr("wizard.goals.marketplace.nextSeparate"),
      ],
      access: tr("wizard.goals.marketplace.accessOwner"),
    };
  }
  if (goal === "ai") {
    const caps = changes?.capabilities ?? {};
    const external = values["inference-location"] === "external";
    const apiNodes = values["comfyui-api-nodes"] === true;
    const isAnything = backendId === "anythingllm";
    const parts = [
      isAnything
        ? tr("wizard.goals.ai.resultAnythingllm")
        : tr("wizard.goals.ai.resultPrivateChat"),
      ...(caps["web-search"] && caps["web-search"] !== "off"
        ? [tr("wizard.catalog.ai.module.web-search.title")]
        : []),
      ...(caps["document-parsing"] && caps["document-parsing"] !== "off"
        ? [tr("wizard.catalog.ai.module.document-parsing.title")]
        : []),
      ...(caps["image-video"] && caps["image-video"] !== "off"
        ? [tr("wizard.catalog.ai.bundle.creative-studio.title")]
        : []),
      ...(caps.assistant && caps.assistant !== "off"
        ? [tr("wizard.catalog.ai.bundle.personal-assistant.title")]
        : []),
      ...(caps["agent-control-plane"] && caps["agent-control-plane"] !== "off"
        ? [tr("wizard.catalog.ai.bundle.agent-teams.title")]
        : []),
    ];
    return {
      title: parts.join(" · "),
      next: [
        external
          ? tr("wizard.goals.ai.nextExternal")
          : `${tr("wizard.goals.ai.nextLocal")} ${aiHardwareNotice(hardware)}`,
        ...(caps["image-video"] && caps["image-video"] !== "off"
          ? [
              tr(
                apiNodes
                  ? "wizard.goals.ai.nextImagesApi"
                  : "wizard.goals.ai.nextImagesLocal",
              ),
            ]
          : []),
        ...(caps.assistant && caps.assistant !== "off"
          ? [tr("wizard.goals.ai.nextAssistant")]
          : []),
        ...(caps["agent-control-plane"] &&
        caps["agent-control-plane"] !== "off"
          ? [tr("wizard.goals.ai.nextAgents")]
          : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access:
        external || apiNodes
          ? tr("wizard.goals.ai.accessExternal")
          : tr("wizard.goals.ai.accessLocal"),
    };
  }
  if (goal === "dev") {
    const caps = changes?.capabilities ?? {};
    const isForgejo = backendId === "forgejo";
    const parts = [
      isForgejo ? "Forgejo" : "Gitea",
      ...(caps["ci-workflows"] && caps["ci-workflows"] !== "off"
        ? [tr("wizard.catalog.dev.module.ci-workflows.title")]
        : []),
      ...(caps["agent-orchestrator"] && caps["agent-orchestrator"] !== "off"
        ? [tr("wizard.catalog.dev.module.agent-orchestrator.title")]
        : []),
      ...(caps["agent-harness"] && caps["agent-harness"] !== "off"
        ? [tr("wizard.catalog.dev.module.agent-harness.title")]
        : []),
      ...(caps["browser-testing"] && caps["browser-testing"] !== "off"
        ? [tr("wizard.catalog.dev.module.browser-testing.title")]
        : []),
      ...(caps["test-devices"] && caps["test-devices"] !== "off"
        ? [tr("wizard.catalog.dev.module.test-devices.title")]
        : []),
    ];
    return {
      title: parts.join(" · "),
      next: [
        tr("wizard.goals.dev.nextGit"),
        ...(caps["ci-workflows"] && caps["ci-workflows"] !== "off"
          ? [tr("wizard.goals.dev.nextCi")]
          : []),
        ...(caps["agent-orchestrator"] === "opencode"
          ? [tr("wizard.goals.dev.nextOpencode")]
          : []),
        ...(caps["agent-harness"] && caps["agent-harness"] !== "off"
          ? [tr("wizard.goals.dev.nextOpenHands")]
          : []),
        ...(caps["test-devices"] && caps["test-devices"] !== "off"
          ? [tr("wizard.goals.dev.nextTestDevices")]
          : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access: tr("wizard.result.sharing"),
    };
  }
  if (goal === "smart-home") {
    if (backendId === "openhab") {
      return {
        title: tr("wizard.goals.smartHome.resultOpenhab"),
        next: [
          tr("wizard.goals.smartHome.nextOpenhab"),
          ...(changingApp ? [tr("wizard.result.migration")] : []),
        ],
        access: tr("wizard.result.sharing"),
      };
    }
    const origin = smartHomeOrigin(values);
    if (!origin && draft.flow?.questions.some(({ id }) => id === ORIGIN)) {
      return {
        title: tr("wizard.goals.smartHome.resultOpen"),
        next: [tr("wizard.goals.smartHome.originOpen")],
        access: tr("wizard.result.sharing"),
      };
    }
    if (origin === "existing") {
      return {
        title: tr("wizard.goals.smartHome.resultExisting"),
        next: [tr("wizard.goals.smartHome.nextExisting")],
        access: tr("wizard.goals.smartHome.accessExisting"),
      };
    }
    const parts = [
      tr("wizard.goals.smartHome.resultNew"),
      ...(values["mqtt-broker"] === true ? ["Mosquitto"] : []),
      ...(values.esphome === true ? ["ESPHome"] : []),
      ...(values["zigbee-bridge"] === true ? ["Zigbee2MQTT"] : []),
      ...(values["matter-server"] === true ? ["Matter"] : []),
    ];
    return {
      title: parts.join(" · "),
      next: [
        tr("wizard.goals.smartHome.nextPair"),
        ...(values["lan-discovery"] === true
          ? [tr("wizard.goals.smartHome.nextLanDiscovery")]
          : []),
        ...(values["matter-server"] === true
          ? [tr("wizard.goals.smartHome.nextMatter")]
          : []),
        ...(values["zigbee-bridge"] === true
          ? [tr("wizard.goals.smartHome.nextZigbee")]
          : []),
        ...(values["operating-form"] === "haos"
          ? [tr("wizard.goals.smartHome.nextHaos")]
          : []),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access:
        values["lan-discovery"] === true
          ? tr("wizard.goals.smartHome.accessLan")
          : tr("wizard.result.sharing"),
    };
  }
  if (goal === "mail") {
    const dedicated = changes?.capabilities["node-role"] === "stalwart";
    const wish = backendId === "paperwork";
    if (dedicated) {
      return {
        title: tr("wizard.goals.mail.resultStalwart"),
        next: [
          tr("wizard.goals.mail.nextStalwartServer"),
          tr("wizard.goals.mail.nextStalwartDns"),
        ],
        access: tr("wizard.goals.mail.accessStalwart"),
      };
    }
    if (wish) {
      return {
        title: tr("wizard.goals.mail.resultWish"),
        next: [tr("wizard.goals.mail.nextWish")],
        access: tr("wizard.result.sharing"),
      };
    }
    const clientName =
      backendId === "snappymail" ? "SnappyMail" : "Roundcube Webmail";
    return {
      title: tr("wizard.goals.mail.resultClient", { app: clientName }),
      next: [
        tr("wizard.goals.mail.nextClient", { app: clientName }),
        ...(changingApp ? [tr("wizard.result.migration")] : []),
      ],
      access: tr("wizard.result.sharing"),
    };
  }
  return undefined;
}
