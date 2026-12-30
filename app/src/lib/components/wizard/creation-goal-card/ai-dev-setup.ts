import {
  acceleratorFromGpu,
  type SetupHardwareHints,
  type UseCaseSetupChoice,
  type UseCaseSetupFlow,
  type UseCaseSetupQuestion,
} from "@kombiverselabs/ui/usecase";
import type {
  UseCaseCapability,
  UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import { tr } from "#lib/i18n.svelte.js";

type Answers = Record<string, string[]>;

export const AI_MAIN_CAPABILITIES = [
  "web-search",
  "document-parsing",
  "image-video",
  "assistant",
] as const;

export const AI_ADVANCED_CAPABILITIES = [
  "agent-control-plane",
  "vectors",
  "observability",
] as const;

export const DEV_MAIN_CAPABILITIES = [
  "ci-workflows",
  "agent-orchestrator",
  "agent-harness",
] as const;

export const DEV_TESTING_CAPABILITIES = [
  "browser-testing",
  "test-devices",
] as const;

function hasGpu(hardware: SetupHardwareHints): boolean {
  return acceleratorFromGpu(hardware.gpu) !== undefined;
}

function ramGb(hardware: SetupHardwareHints): number | undefined {
  return hardware.ramMb ? Math.round(hardware.ramMb / 1024) : undefined;
}

function capabilityTools(capability: UseCaseCapability): string[] {
  const tools = [capability.default.id];
  if (
    capability.alternative?.realization === "install" &&
    capability.alternative.id
  ) {
    tools.push(capability.alternative.id);
  }
  return tools;
}

function capabilityEffect(capability: UseCaseCapability) {
  return capability.default.realization === "install"
    ? { capabilities: { [capability.id]: capability.default.id } }
    : undefined;
}

function toolQuestion(
  capability: UseCaseCapability,
  when: UseCaseSetupQuestion["when"],
  disableOption?: (id: string) => string | undefined,
): UseCaseSetupQuestion | undefined {
  if (!capability.alternative) return undefined;
  const options = [capability.default, capability.alternative];
  return {
    id: `tool-${capability.id}`,
    level: 3,
    step: capability.name,
    title: tr("wizard.goals.toolChoice", { task: capability.name }),
    help: capability.help,
    kind: "single",
    default: capability.default.id,
    when,
    choices: options.map((option, index) => ({
      id: option.id,
      label: option.name,
      description: option.note ?? option.pending,
      recommended: index === 0,
      tools: [option.id],
      realization: option.realization,
      disabledReason: disableOption?.(option.id),
      effect: {
        capabilities: {
          [capability.id]:
            option.realization === "install" ? option.id : "off",
        },
      },
    })),
  };
}

/** Honest hardware guidance for AI: distinguish 8 GiB vs 12 GiB standard
 * profiles and whether an accelerator was detected on the chosen server. */
export function aiHardwareNotice(hardware: SetupHardwareHints): string {
  const ram = ramGb(hardware);
  const gpu = hasGpu(hardware);
  if (ram !== undefined && ram < 8) {
    return tr("wizard.goals.ai.ramLow", { ram: String(ram) });
  }
  if (ram !== undefined && ram < 12) {
    return tr("wizard.goals.ai.ramSmallOnly", { ram: String(ram) });
  }
  if (ram !== undefined && gpu) {
    return tr("wizard.goals.ai.ramGpuReady", {
      ram: String(ram),
      gpu: hardware.gpu ?? "",
    });
  }
  if (ram !== undefined) {
    return tr("wizard.goals.ai.ramCpuReady", { ram: String(ram) });
  }
  return tr("wizard.goals.ai.ramGuidance");
}

/**
 * Reshape AI into concrete, non-overlapping everyday choices:
 * private chat + Ollama are already included by the selected app above,
 * so Step 1 asks only for real additional workloads, Step 2 asks where
 * models run, and technical overrides sit under Progressive Disclosure.
 */
export function buildAiFlow(
  view: UseCaseCatalogView,
  backendId: string | undefined,
  hardware: SetupHardwareHints,
  baseFlow: UseCaseSetupFlow | undefined,
): UseCaseSetupFlow | undefined {
  const capabilities = view.capabilities ?? [];
  if (!capabilities.length) return baseFlow;
  const byId = new Map(capabilities.map((entry) => [entry.id, entry]));
  const isAnything = backendId === "anythingllm";
  const gpu = hasGpu(hardware);

  const baseCapabilities: Record<string, string> = {};
  for (const cap of capabilities) {
    if (cap.id === "inference") baseCapabilities[cap.id] = cap.default.id;
    else if (cap.id === "chat")
      baseCapabilities[cap.id] = isAnything ? "anythingllm" : "open-webui";
    else baseCapabilities[cap.id] = "off";
  }

  const mainChoices: UseCaseSetupChoice[] = [];
  for (const id of AI_MAIN_CAPABILITIES) {
    const cap = byId.get(id);
    if (!cap) continue;
    const bundle = view.bundles?.find((b) => b.defaults.includes(id));
    if (id === "document-parsing") {
      mainChoices.push({
        id,
        label: cap.name,
        description: isAnything
          ? undefined
          : [cap.help, tr("wizard.goals.ai.docsToolsNote")]
              .filter(Boolean)
              .join(" · "),
        disabledReason: isAnything
          ? tr("wizard.goals.ai.anythingllmReadsDocs")
          : undefined,
        tools: isAnything ? ["anythingllm"] : capabilityTools(cap),
        realization: cap.default.realization,
        effect: isAnything ? undefined : capabilityEffect(cap),
      });
    } else if (id === "image-video") {
      mainChoices.push({
        id,
        label: bundle?.name ?? cap.name,
        description: tr(
          gpu ? "wizard.goals.ai.gpuDetected" : "wizard.goals.ai.gpuRecommended",
        ),
        tools: capabilityTools(cap),
        realization: cap.default.realization,
        effect: capabilityEffect(cap),
      });
    } else if (id === "assistant") {
      mainChoices.push({
        id,
        label: bundle?.name ?? cap.name,
        description: bundle?.help ?? cap.help,
        tools: capabilityTools(cap),
        realization: cap.default.realization,
        effect: capabilityEffect(cap),
      });
    } else {
      mainChoices.push({
        id,
        label: cap.name,
        description: cap.help,
        tools: capabilityTools(cap),
        realization: cap.default.realization,
        effect: capabilityEffect(cap),
      });
    }
  }

  const questions: UseCaseSetupQuestion[] = [];
  if (mainChoices.length) {
    questions.push({
      id: "ai-extras",
      level: 1,
      step: tr("wizard.goals.ai.stepExtras"),
      title: tr("wizard.goals.ai.extrasTitle"),
      help: tr(
        isAnything
          ? "wizard.goals.ai.startAnythingllm"
          : "wizard.goals.ai.startOpenWebui",
      ),
      kind: "multi",
      default: [],
      choices: mainChoices,
    });
  }

  const existing = new Map(
    (baseFlow?.questions ?? []).map((entry) => [entry.id, entry]),
  );

  // Step 2 (level 1): where models run + honest hardware/privacy facts.
  const location = existing.get("inference-location");
  if (location) {
    questions.push({
      ...location,
      level: 1,
      step: tr("wizard.goals.ai.stepWhere"),
      help: aiHardwareNotice(hardware),
      choices: location.choices.map((choice) =>
        choice.id === "local"
          ? {
              ...choice,
              tools: ["ollama"],
            }
          : choice.id === "external"
            ? {
                ...choice,
                description: tr("wizard.goals.ai.externalLeavesHome"),
              }
            : choice,
      ),
    });
  }

  // Progressive disclosure (level 3): advanced AI services.
  const advancedChoices: UseCaseSetupChoice[] = [];
  for (const id of AI_ADVANCED_CAPABILITIES) {
    const cap = byId.get(id);
    if (!cap) continue;
    const bundle = view.bundles?.find((b) => b.defaults.includes(id));
    advancedChoices.push({
      id,
      label: bundle?.name ?? cap.name,
      description: [
        bundle?.help ?? cap.help,
        id === "agent-control-plane"
          ? tr("wizard.goals.ai.sandboxNote")
          : undefined,
      ]
        .filter(Boolean)
        .join(" · "),
      tools: capabilityTools(cap),
      realization: cap.default.realization,
      effect: capabilityEffect(cap),
    });
  }
  if (advancedChoices.length) {
    questions.push({
      id: "ai-advanced",
      level: 3,
      step: tr("wizard.goals.ai.stepAdvanced"),
      title: tr("wizard.goals.ai.advancedTitle"),
      kind: "multi",
      default: [],
      choices: advancedChoices,
    });
  }

  // Tool choices (level 3), excluding chat (owned by the app picker above).
  const docCap = byId.get("document-parsing");
  if (docCap && !isAnything) {
    const q = toolQuestion(docCap, [
      { question: "ai-extras", anyOf: ["document-parsing"] },
    ]);
    if (q) questions.push(q);
  }
  const infCap = byId.get("inference");
  if (infCap) {
    const q = toolQuestion(infCap, [
      { question: "inference-location", anyOf: ["local"] },
    ]);
    if (q) questions.push(q);
  }
  for (const id of ["image-video", "assistant"] as const) {
    const cap = byId.get(id);
    if (!cap) continue;
    const q = toolQuestion(cap, [{ question: "ai-extras", anyOf: [id] }]);
    if (q) questions.push(q);
  }
  for (const id of ["agent-control-plane", "observability"] as const) {
    const cap = byId.get(id);
    if (!cap) continue;
    const q = toolQuestion(cap, [{ question: "ai-advanced", anyOf: [id] }]);
    if (q) questions.push(q);
  }

  // Hardware & model settings under Progressive Disclosure.
  for (const settingId of ["accelerator", "model-size", "extras", "extras-2", "profile"]) {
    const q = existing.get(settingId);
    if (!q) continue;
    if (settingId === "extras-2") {
      // ComfyUI API nodes only apply when image generation is active.
      questions.push({
        ...q,
        level: 4,
        when: [{ question: "ai-extras", anyOf: ["image-video"] }],
      });
    } else {
      questions.push({
        ...q,
        level: Math.max(q.level ?? 3, 3),
      });
    }
  }

  return {
    useCase: "ai",
    base: {
      capabilities: baseCapabilities,
      settings: baseFlow?.base.settings ?? {},
    },
    questions,
  };
}

/**
 * Reshape Development into one flat everyday step (CI, coding agents,
 * autonomous coding agent) and move testing VMs, tool alternatives and
 * sizing into Progressive Disclosure. Guard OpenHands -> AI and
 * Forgejo Actions Runner -> Forgejo honestly in place.
 */
export function buildDevFlow(
  view: UseCaseCatalogView,
  backendId: string | undefined,
  aiEnabled: boolean,
  baseFlow: UseCaseSetupFlow | undefined,
): UseCaseSetupFlow | undefined {
  const capabilities = view.capabilities ?? [];
  if (!capabilities.length) return baseFlow;
  const byId = new Map(capabilities.map((entry) => [entry.id, entry]));
  const isForgejo = backendId === "forgejo";
  const gitName =
    view.components.find((item) => item.id === backendId)?.name ??
    (isForgejo ? "Forgejo" : "Gitea");

  const baseCapabilities: Record<string, string> = {};
  for (const cap of capabilities) {
    if (cap.required) continue;
    baseCapabilities[cap.id] = "off";
  }

  const mainChoices: UseCaseSetupChoice[] = [];
  for (const id of DEV_MAIN_CAPABILITIES) {
    const cap = byId.get(id);
    if (!cap) continue;
    if (id === "ci-workflows") {
      mainChoices.push({
        id,
        label: cap.name,
        description: cap.help,
        tools: isForgejo ? ["woodpecker", "forgejo-runner"] : ["woodpecker"],
        realization: cap.default.realization,
        effect: capabilityEffect(cap),
      });
    } else if (id === "agent-orchestrator") {
      mainChoices.push({
        id,
        label: cap.name,
        description: [cap.help, tr("wizard.goals.dev.orchestratorToolsNote")]
          .filter(Boolean)
          .join(" · "),
        tools: capabilityTools(cap),
        realization: cap.default.realization,
        effect: capabilityEffect(cap),
      });
    } else if (id === "agent-harness") {
      mainChoices.push({
        id,
        label: cap.name,
        description: aiEnabled
          ? [cap.help, tr("wizard.goals.dev.needsGvisor")]
              .filter(Boolean)
              .join(" · ")
          : undefined,
        disabledReason: aiEnabled ? undefined : tr("wizard.goals.dev.needsAi"),
        tools: capabilityTools(cap),
        realization: cap.default.realization,
        effect: aiEnabled ? capabilityEffect(cap) : undefined,
      });
    }
  }

  const questions: UseCaseSetupQuestion[] = [];
  if (mainChoices.length) {
    questions.push({
      id: "dev-extras",
      level: 1,
      step: tr("wizard.goals.dev.stepExtras"),
      title: tr("wizard.goals.dev.extrasTitle"),
      help: tr("wizard.goals.dev.start", { app: gitName }),
      kind: "multi",
      default: [],
      choices: mainChoices,
    });
  }

  // Progressive disclosure (level 3): virtual test devices & headless browser.
  const testingChoices: UseCaseSetupChoice[] = [];
  for (const id of DEV_TESTING_CAPABILITIES) {
    const cap = byId.get(id);
    if (!cap) continue;
    testingChoices.push({
      id,
      label: cap.name,
      description: [
        cap.help,
        id === "test-devices" ? tr("wizard.goals.dev.needsKvm") : undefined,
      ]
        .filter(Boolean)
        .join(" · "),
      tools: capabilityTools(cap),
      realization: cap.default.realization,
      effect: capabilityEffect(cap),
    });
  }
  if (testingChoices.length) {
    questions.push({
      id: "dev-testing",
      level: 3,
      step: tr("wizard.goals.dev.stepTesting"),
      title: tr("wizard.goals.dev.testingTitle"),
      kind: "multi",
      default: [],
      choices: testingChoices,
    });
  }

  // Tool pickers (level 3).
  const ciCap = byId.get("ci-workflows");
  if (ciCap) {
    const q = toolQuestion(
      ciCap,
      [{ question: "dev-extras", anyOf: ["ci-workflows"] }],
      (optionId) =>
        optionId === "forgejo-runner" && !isForgejo
          ? tr("wizard.goals.dev.needsForgejo")
          : undefined,
    );
    if (q) questions.push(q);
  }
  for (const id of ["agent-orchestrator", "agent-harness"] as const) {
    const cap = byId.get(id);
    if (!cap) continue;
    const q = toolQuestion(cap, [{ question: "dev-extras", anyOf: [id] }]);
    if (q) questions.push(q);
  }
  const devicesCap = byId.get("test-devices");
  if (devicesCap) {
    const q = toolQuestion(devicesCap, [
      { question: "dev-testing", anyOf: ["test-devices"] },
    ]);
    if (q) questions.push(q);
  }

  const profile = baseFlow?.questions.find((entry) => entry.id === "profile");
  if (profile) questions.push({ ...profile, level: 4 });

  return {
    useCase: "dev",
    base: {
      capabilities: baseCapabilities,
      settings: baseFlow?.base.settings ?? {},
    },
    questions,
  };
}

/**
 * Hydrate reshaped AI / Dev setup answers from the actual executable
 * capabilities so reopening any draft (including legacy bundle drafts)
 * preserves every choice identically without losing recorded wishes.
 */
export function hydrateAiDevAnswers(
  goal: "ai" | "dev",
  stored: Answers | undefined,
  capabilities: Record<string, string> | undefined,
): Answers {
  const next: Answers = { ...stored };
  const caps = capabilities ?? {};

  const active = (id: string): boolean => {
    const val = caps[id];
    if (val && val !== "off") return true;
    // Preserve recorded tool wishes (e.g., Goose, InvokeAI, Langflow).
    const tool = next[`tool-${id}`]?.[0];
    return val === "off" && Boolean(tool) && tool !== "off";
  };

  if (goal === "ai") {
    const extras = AI_MAIN_CAPABILITIES.filter(active);
    const advanced = AI_ADVANCED_CAPABILITIES.filter(active);
    if (extras.length || !next["ai-extras"]) next["ai-extras"] = [...extras];
    if (advanced.length || !next["ai-advanced"])
      next["ai-advanced"] = [...advanced];
    for (const id of [...AI_MAIN_CAPABILITIES, ...AI_ADVANCED_CAPABILITIES, "inference"]) {
      const val = caps[id];
      if (val && val !== "off") next[`tool-${id}`] = [val];
    }
    return next;
  }

  const extras = DEV_MAIN_CAPABILITIES.filter(active);
  const testing = DEV_TESTING_CAPABILITIES.filter(active);
  if (extras.length || !next["dev-extras"]) next["dev-extras"] = [...extras];
  if (testing.length || !next["dev-testing"])
    next["dev-testing"] = [...testing];
  for (const id of [...DEV_MAIN_CAPABILITIES, ...DEV_TESTING_CAPABILITIES]) {
    const val = caps[id];
    if (val && val !== "off") next[`tool-${id}`] = [val];
  }
  return next;
}
