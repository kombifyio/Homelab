import { tr } from "#lib/i18n.svelte.js";
import {
  list,
  type BlueprintIssue,
  type BlueprintPatchOperation,
  type BlueprintRepair,
  type BlueprintChoice,
} from "#lib/api/blueprintReport.js";
import { isLevel, buttonPatch } from "#lib/wizard/blueprintRepairs.js";
import {
  appName,
  groupName,
  roleName,
  settingName,
  levelName,
} from "./names.js";
const OMIT_PATH = /^\/omit\/(groups|workloads|roles|preferences)\/-$/;
const LEVEL_PATH = /^\/workloadSetupLevels\/([^/]+)$/;
export interface Action {
  key: string;
  label: string;
  repair: BlueprintRepair;
  primary: boolean;
}
function omittedNames(patch: BlueprintPatchOperation[]) {
  return patch.flatMap(({ path, value }) => {
    const kind = OMIT_PATH.exec(path)?.[1];
    return kind ? [{ kind, id: String(value) }] : [];
  });
}
function omitLabel(kind: string, id: string): string {
  if (kind === "roles")
    return tr("wizard.blueprint.role", { role: roleName(id) });
  if (kind === "preferences")
    return `${groupName(id.split("/")[0]!)}: ${settingName(id)}`;
  return kind === "groups" ? groupName(id) : appName(id);
}

function wantedLevels(patch: BlueprintPatchOperation[]): Map<string, string> {
  const wanted = new Map<string, string>();
  for (const { path, value } of patch) {
    if (path === "/workloadSetupLevels" && value && typeof value === "object")
      for (const [id, level] of Object.entries(value))
        wanted.set(id, String(level));
    const id = LEVEL_PATH.exec(path)?.[1];
    if (id && isLevel(value)) wanted.set(id, value);
  }
  return wanted;
}

function actionLabel(
  repair: BlueprintRepair,
  patch: BlueprintPatchOperation[],
): string {
  const { op, path, value } = patch[0]!;
  if (path.startsWith("/placements/") && typeof value === "string")
    return tr("wizard.blueprint.action.place", { server: value });
  if (path.startsWith("/consents/")) {
    if (op === "remove") return tr("wizard.blueprint.action.withdraw");
    if (repair.kind === "keep_home") return tr("wizard.blueprint.action.keep");
    if (repair.kind === "take_blueprint")
      return tr("wizard.blueprint.action.take");
    return tr(
      repair.kind === "accept_gap"
        ? "wizard.blueprint.action.acceptGap"
        : "wizard.blueprint.action.allow",
    );
  }
  if (path === "/coLocations/-") return tr("wizard.blueprint.action.colocate");
  if (op === "remove") return tr("wizard.blueprint.action.resetLevel");
  return tr("wizard.blueprint.action.levels", {
    apps: [...wantedLevels(patch).keys()].map((id) => appName(id)).join(", "),
  });
}

/** Buttons for these repairs; each patch is offered once in the whole report. */
export function actionsOf(
  repairs: BlueprintRepair[] | null,
  seen: Set<string>,
): Action[] {
  return list(repairs).flatMap((repair) => {
    const patch = buttonPatch(repair);
    if (!patch.length || omittedNames(patch).length) return [];
    const key = JSON.stringify(patch);
    if (seen.has(key)) return [];
    seen.add(key);
    const primary = wantedLevels(patch).size > 0;
    return [{ key, label: actionLabel(repair, patch), repair, primary }];
  });
}

/** Two patches that leave the same things out are one choice; the fuller one
 * also clears what the omission would leave behind. */
export function omissionsOf(
  issues: BlueprintIssue[],
  seen: Set<string>,
): Action[] {
  const found = new Map<string, { action: Action; size: number }>();
  for (const repair of issues.flatMap((issue) => list(issue.repairs))) {
    const patch = buttonPatch(repair);
    const names = omittedNames(patch);
    if (!names.length) continue;
    const key = names
      .map(({ kind, id }) => `${kind}:${id}`)
      .sort()
      .join("|");
    if (seen.has(key) || (found.get(key)?.size ?? 0) >= patch.length) continue;
    const label = tr("wizard.blueprint.action.omit", {
      name: names.map(({ kind, id }) => omitLabel(kind, id)).join(", "),
    });
    found.set(key, {
      action: { key, label, repair, primary: false },
      size: patch.length,
    });
  }
  for (const key of found.keys()) seen.add(key);
  return [...found.values()].map(({ action }) => action);
}

export function levelsOf(
  repairs: BlueprintRepair[],
  choices: BlueprintChoice[],
) {
  const wanted = wantedLevels(repairs.flatMap(buttonPatch));
  return [...wanted].map(([id, level]) => {
    const choice = choices.find(({ workload }) => workload === id);
    return {
      app: appName(id, choice?.group),
      from: levelName(choice?.setupLevel),
      to: levelName(level),
    };
  });
}
