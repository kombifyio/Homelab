import type { GoalsSlice } from "#lib/creation/core/index.js";
import {
  pendingSetupMessage,
  setupConflictMessage,
} from "#lib/creation/core/validation.js";
import {
  installsService,
  type UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  selectedBackend,
  type CreationGoal,
  type CreationStackChoices,
} from "#lib/wizard/creationGoals.js";
import { appWords } from "#lib/wizard/creationGoalText.js";
import { setupConflict } from "#lib/wizard/setup-decisions.js";
import { STACK_DEFAULT_BOOTSTRAP_LEVEL } from "#lib/wizard/types.js";
import { FIRST_STEPS_QUESTION } from "#lib/wizard/useCaseOnboarding.js";
import {
  bootstrapLevelLabel,
  isBootstrapLevelDowngraded,
} from "./goal-card-helpers.js";
import { smartHomeOriginOpen } from "./smart-home-mail-setup.js";
import type { GoalSetup } from "./setup-flow.js";
import { chosenExtras, householdResult } from "./household-result.js";

function draftAccess(
  config: GoalsSlice,
  goal: string,
  stack?: CreationStackChoices,
) {
  const access = stack?.useCaseAccessEnabled
    ? config.useCaseAccess?.[goal]
    : undefined;
  if (!access || access.mode === "inherit") {
    if (stack?.accessMode === "home") return tr("wizard.access.home.label");
    if (stack?.accessMode === "anywhere")
      return tr("wizard.access.anywhere.label");
    return tr("layout.addUseCases.access.inherited");
  }
  return [
    tr(
      access.mode === "local"
        ? "layout.addUseCases.access.reach.local"
        : "layout.addUseCases.access.reach.remote",
    ),
    tr(`layout.addUseCases.access.people.${access.audience ?? "owner"}`),
  ].join(" · ");
}

/** A decision on an inactive card must also clear its completion mark. */
export function goalDecision(
  card: CreationGoal,
  view: UseCaseCatalogView | undefined,
  config: GoalsSlice,
  stack: CreationStackChoices | undefined,
) {
  const values = config.useCaseSettings?.[card.id] ?? {};
  const evidence = stack?.evidence;
  const preview = evidence?.preview;
  const answer =
    preview?.release === view?.releaseTag ? preview?.goals[card.id] : undefined;
  const selected = selectedBackend(view, values.backend);
  const missing = Boolean(values.backend && selected?.id !== values.backend);
  const pending = stack?.unresolved?.find((item) => item.goal === card.id);
  const conflict = setupConflict(config, card.id);
  const issue = pending
    ? pendingSetupMessage(pending.reserved)
    : conflict
      ? setupConflictMessage(conflict)
      : undefined;
  // The question has to be seen: without its answer nothing can be accepted.
  const originOpen =
    card.id === "smart-home" &&
    (smartHomeOriginOpen(config, view) ||
      Boolean(stack?.smartHomeExistingConflict));
  const needsDecision =
    Boolean(issue) ||
    missing ||
    originOpen ||
    answer?.status === "decision" ||
    Boolean(evidence?.decisions?.includes(card.id));
  const saved = view?.deliverable === false || answer?.status === "saved";
  return { answer, selected, missing, issue, originOpen, needsDecision, saved };
}

/** The local resolver describes choices. Only a matched server response
 * may describe the release's planned applications. Never show raw draft
 * values, private addresses or an unknown application id as a label. */
export function goalResult(
  card: CreationGoal,
  draft: GoalSetup,
  config: GoalsSlice,
  stack: CreationStackChoices | undefined,
  example: boolean,
) {
  const { catalogView: view, changes, values, result } = draft;
  const evidence = example ? undefined : stack?.evidence;
  const { answer, selected, missing, issue, originOpen, needsDecision, saved } =
    goalDecision(card, view, config, example ? undefined : stack);
  const dedicated =
    card.id === "mail" &&
    config.useCaseCapabilities?.mail?.["node-role"] === "stalwart";
  const preference =
    selected && !installsService(selected)
      ? appWords(card.id, selected).name
      : undefined;
  const component = (id: string) => {
    const item = view?.components.find((entry) => entry.id === id);
    if (!item || item.realization === "recorded") return undefined;
    return appWords(card.id, item);
  };
  const components = (ids: string[]) =>
    [...new Set(ids)].map(component).filter((item) => item !== undefined);
  const names = (ids: string[]) => [
    ...new Set(components(ids).map((item) => item.name)),
  ];
  const applications = Array.isArray(answer?.applications)
    ? answer.applications
    : [];
  const proposed = names(applications);
  const planned =
    answer?.status === "planned" &&
    view?.deliverable === true &&
    proposed.length > 0 &&
    applications.every((id) => component(id) !== undefined);
  const state:
    | "decision"
    | "saved"
    | "example"
    | "planned"
    | "waiting"
    | "pending"
    | "unavailable" = needsDecision
    ? "decision"
    : saved
      ? "saved"
      : example
        ? "example"
        : planned
          ? "planned"
          : evidence?.state === "waiting"
            ? "waiting"
            : answer?.status === "pending"
              ? "pending"
              : "unavailable";
  // A proposal is never substituted for a released selection. In particular
  // a recorded alternative can coexist with a different planned application.
  // The flow's tool list includes intermediate recommendations (e.g.
  // Paperless before a later answer chose Papra). The resolved module
  // values contain only the choice which still owns each decision.
  const tools = Object.values(changes?.capabilities ?? {}).filter(
    (id) => id !== "off",
  );
  const exampleTools =
    selected && !preference && !dedicated ? [selected.id, ...tools] : tools;
  const extras =
    card.id === "photos" || card.id === "media" || card.id === "smart-home"
      ? chosenExtras(view, values)
      : [];
  const apps =
    state === "planned"
      ? proposed
      : state === "example"
        ? names([...exampleTools, ...extras])
        : [];
  // The compact card can name suggested tools before the server replies.
  // Keep the label provisional until we have the exact release projection.
  const packageApps =
    saved ||
    needsDecision ||
    (card.id === "smart-home" && values["instance-origin"] === "existing")
      ? []
      : components(
          state === "planned" ? applications : [...exampleTools, ...extras],
        );
  // Only name explicit draft choices while the plan is unavailable. The
  // resolver also knows defaults which nobody has chosen or confirmed.
  const localChoices =
    state === "waiting" || state === "pending" || state === "unavailable"
      ? names([
          ...(values.backend && selected && !preference && !dedicated
            ? [selected.id]
            : []),
          ...Object.values(config.useCaseCapabilities?.[card.id] ?? {}),
          ...extras,
        ])
      : [];
  const ownLevel = config.workloadBootstrapLevels?.[card.id];
  const level = stack?.bare
    ? "clean"
    : (ownLevel ??
      (stack?.inheritsDepth
        ? undefined
        : (stack?.bootstrapLevel ?? STACK_DEFAULT_BOOTSTRAP_LEVEL)));
  const depth = !level
    ? tr("wizard.step.inherited")
    : stack?.bare || ownLevel
      ? bootstrapLevelLabel(level)
      : tr("wizard.bootstrapLevels.level.inherit", {
          level: bootstrapLevelLabel(level),
        });
  const firstSteps = result?.questions.find(
    (entry) => entry.id === FIRST_STEPS_QUESTION,
  );
  const after =
    firstSteps?.choices
      .filter((choice) =>
        changes?.answers[FIRST_STEPS_QUESTION]?.includes(choice.id),
      )
      .map((choice) => choice.label) ?? [];
  const recorded = [
    ...new Set([
      ...(preference ? [preference] : []),
      ...(result?.recorded ?? []),
    ]),
  ];
  const manualDisk = values["library-volume"] === "dedicated-disk";
  return {
    state,
    household:
      saved || needsDecision || !view
        ? undefined
        : householdResult(
            card.id,
            draft,
            evidence?.changingApps?.includes(card.id) ?? false,
          ),
    apps,
    packageApps,
    localChoices,
    preference,
    recorded,
    manualDisk,
    after,
    access: draftAccess(config, card.id, stack),
    level,
    depth,
    downgraded:
      !saved && !stack?.bare && isBootstrapLevelDowngraded(stack, ownLevel),
    server: evidence?.server ?? "unknown",
    target: evidence?.target ?? "none",
    saved,
    issue,
    originOpen,
    needsDecision,
    dedicated,
    missing,
    blocked: evidence?.server === "blocked" || evidence?.server === "tight",
  } as const;
}

export type GoalResult = ReturnType<typeof goalResult>;
