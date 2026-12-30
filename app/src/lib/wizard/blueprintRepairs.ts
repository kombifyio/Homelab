import type {
  BlueprintBinding,
  BlueprintPatchOperation,
  BlueprintRepair,
  BlueprintReport,
} from "#lib/api/blueprintReport.js";
import {
  WORKLOAD_BOOTSTRAP_LEVELS,
  type WorkloadBootstrapLevel,
} from "#lib/wizard/types.js";

const key = /^[a-z][a-z0-9-]{0,95}$/;
const preference = /^[a-z][a-z0-9-]{0,95}\/[a-z][a-z0-9-]{0,95}$/;
const roles = new Set(["controller", "worker", "storage", "edge"]);
type Edit = (binding: BlueprintBinding) => void;

export function isLevel(
  value: unknown,
): value is "clean" | "identity" | "tailored" {
  return value === "clean" || value === "identity" || value === "tailored";
}

function checked(condition: unknown): asserts condition {
  if (!condition) throw new Error("Invalid repair for this configuration");
}

// Both the buttons and the request use this allowlist. A proposal may only
// edit the local binding. Never follow arbitrary pointer paths into it.
function editFor({
  op,
  path,
  value,
}: BlueprintPatchOperation): Edit | undefined {
  if (
    op === "add" &&
    path === "/consents/-" &&
    typeof value === "string" &&
    /^[a-z0-9]\S{0,255}$/.test(value)
  ) {
    return (local) => {
      checked(Array.isArray(local.consents) && !local.consents.includes(value));
      local.consents.push(value);
    };
  }
  const index = /^\/consents\/(0|[1-9]\d*)$/.exec(path)?.[1];
  if (op === "remove" && index !== undefined) {
    return (local) => {
      checked(
        Array.isArray(local.consents) && Number(index) < local.consents.length,
      );
      local.consents.splice(Number(index), 1);
    };
  }
  const workload = /^\/placements\/([a-z][a-z0-9-]{0,95})$/.exec(path)?.[1];
  if (
    workload &&
    op === "add" &&
    typeof value === "string" &&
    key.test(value)
  ) {
    return (local) => {
      checked(local.placements);
      local.placements[workload] = value;
    };
  }
  const omit = /^\/omit\/(groups|workloads|roles|preferences)\/-$/.exec(
    path,
  )?.[1];
  if (
    op === "add" &&
    omit &&
    typeof value === "string" &&
    (omit === "preferences" ? preference : key).test(value)
  ) {
    return (local) => {
      const list = local.omit[omit as keyof BlueprintBinding["omit"]];
      checked(Array.isArray(list));
      list.push(value);
    };
  }
  if (
    op === "add" &&
    path === "/workloadSetupLevels" &&
    value &&
    typeof value === "object" &&
    !Array.isArray(value)
  ) {
    const entries = Object.entries(value);
    if (
      !entries.length ||
      !entries.every(([ref, level]) => key.test(ref) && isLevel(level))
    )
      return;
    return (local) => {
      checked(!local.workloadSetupLevels);
      local.workloadSetupLevels = Object.fromEntries(entries);
    };
  }
  const ref = /^\/workloadSetupLevels\/([a-z][a-z0-9-]{0,95})$/.exec(path)?.[1];
  if (ref && op === "remove") {
    return (local) => {
      checked(
        local.workloadSetupLevels &&
          Object.hasOwn(local.workloadSetupLevels, ref),
      );
      delete local.workloadSetupLevels[ref];
    };
  }
  if (ref && op === "add" && isLevel(value)) {
    return (local) => {
      checked(local.workloadSetupLevels);
      local.workloadSetupLevels[ref] = value;
    };
  }
  if (
    op === "add" &&
    path === "/coLocations/-" &&
    value &&
    typeof value === "object" &&
    "node" in value &&
    "roles" in value &&
    "confirmed" in value &&
    value.confirmed === true
  ) {
    const { node, roles: assigned } = value;
    if (
      typeof node !== "string" ||
      !key.test(node) ||
      !Array.isArray(assigned) ||
      assigned.length < 2 ||
      new Set(assigned).size !== assigned.length ||
      !assigned.every((role) => roles.has(role))
    )
      return;
    return (local) => {
      checked(Array.isArray(local.coLocations));
      local.coLocations.push({ node, roles: [...assigned], confirmed: true });
    };
  }
  return;
}

function editsFor(repair: BlueprintRepair): Edit[] | undefined {
  const { patch } = repair;
  if (!Array.isArray(patch) || !patch.length) return;
  // Raising a setup depth is its own decision: beside anything else its button
  // would name only the other half.
  const raises = patch.filter(
    (op) => op?.op === "add" && op.path?.startsWith?.("/workloadSetupLevels"),
  ).length;
  if (raises > 0 && raises < patch.length) return;
  const edits: Edit[] = [];
  for (const op of patch) {
    if (
      !op ||
      typeof op.path !== "string" ||
      (patch.length > 1 &&
        (op.path.startsWith("/consents/") ||
          op.path.startsWith("/placements/")))
    )
      return;
    const edit = editFor(op);
    if (!edit) return;
    edits.push(edit);
  }
  return edits;
}

/** Present only whole proposals. Each permission needs its own decision. */
export function buttonPatch(
  repair: BlueprintRepair,
): BlueprintPatchOperation[] {
  return editsFor(repair) ? (repair.patch ?? []) : [];
}

export function repairedBinding(
  report: BlueprintReport,
  repair: BlueprintRepair,
): BlueprintBinding {
  const choices = report.choices ?? [];
  const issues = [
    ...(report.issues ?? []),
    ...choices.flatMap((choice) => choice.issues ?? []),
  ];
  const gaps = [
    ...(report.fit?.platforms ?? []),
    ...(report.fit?.load ?? []),
    ...choices.map((choice) => choice.fit),
  ].flatMap((item) => item?.gaps ?? []);
  checked(
    issues.some((issue) => issue.repairs?.includes(repair)) ||
      gaps.some(
        (gap) => gap.acceptance === "allowed" && gap.repairs?.includes(repair),
      ),
  );
  const edits = editsFor(repair);
  checked(edits);
  const local = structuredClone(report.binding);
  for (const edit of edits) edit(local);
  return local;
}

/** A local alternative to the file's defaults. Only the pinned CLI can
 * determine whether this smaller setup still meets every prerequisite. */
export function setupLimit(
  report: BlueprintReport,
  level: WorkloadBootstrapLevel,
) {
  const { binding, candidate, choices } = report;
  if (
    !report.newHome ||
    binding.setupLevel ||
    binding.workloadSetupLevels ||
    !choices?.length ||
    !isLevel(level)
  )
    return;
  const install = candidate?.install;
  if (!install || typeof install !== "object" || !("bootstrapLevel" in install))
    return;
  const current = install.bootstrapLevel;
  if (!isLevel(current)) return;

  const above = (value: WorkloadBootstrapLevel) =>
    WORKLOAD_BOOTSTRAP_LEVELS.indexOf(value) >
    WORKLOAD_BOOTSTRAP_LEVELS.indexOf(level);
  const stackFrom = above(current) ? current : undefined;
  const apps = [];
  const seen = new Set<string>();
  for (const { workload, group, disposition, setupLevel } of choices) {
    if (disposition === "omitted") continue;
    if (
      disposition !== "add" ||
      !key.test(workload) ||
      seen.has(workload) ||
      !isLevel(setupLevel)
    )
      return;
    seen.add(workload);
    if (above(setupLevel)) apps.push({ workload, group, from: setupLevel });
  }
  if (!seen.size || (!stackFrom && !apps.length)) return;

  // A new default affects future apps too. Never raise a shallower default
  // or carry over permissions from a different proposal.
  const local: BlueprintBinding = { ...binding, consents: [] };
  if (stackFrom) local.setupLevel = level;
  if (apps.length)
    local.workloadSetupLevels = Object.fromEntries(
      apps.map(({ workload }) => [workload, level]),
    );
  return { level, stackFrom, apps, binding: local };
}

export type SetupLimit = NonNullable<ReturnType<typeof setupLimit>>;
