import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  list,
  type BlueprintReport,
  type BlueprintChange,
  type BlueprintMergedField,
} from "#lib/api/blueprintReport.js";
import { isLevel } from "#lib/wizard/blueprintRepairs.js";
import { appName, settingName, levelName, productName } from "./names.js";
const pointerToken = (token: string) =>
  token.replaceAll("~1", "/").replaceAll("~0", "~");
const isRecord = (value: unknown): value is Record<string, unknown> =>
  typeof value === "object" && value !== null && !Array.isArray(value);
/** Only values the catalog declares are shown; anything else is "your value". */
export function fieldValue(
  path: string,
  value: unknown,
  home: boolean,
): string {
  if (value === undefined || value === null || value === "")
    return tr("wizard.blueprint.value.unset");
  if (typeof value === "boolean")
    return tr(
      value ? "wizard.blueprint.value.on" : "wizard.blueprint.value.off",
    );
  if (path.endsWith("/setup-level") && isLevel(value)) return levelName(value);
  if (path.endsWith("/alternative") && typeof value === "string")
    return productName(value);
  return tr(
    home ? "wizard.blueprint.value.mine" : "wizard.blueprint.value.blueprint",
  );
}
const AREAS: Record<string, MessageKey> = {
  modules: "wizard.blueprint.area.modules",
  routes: "wizard.blueprint.area.routes",
  access: "wizard.blueprint.area.access",
  data: "wizard.blueprint.area.data",
  storage: "wizard.blueprint.area.data",
  nodes: "wizard.blueprint.area.nodes",
  sites: "wizard.blueprint.area.nodes",
  controlPlane: "wizard.blueprint.area.nodes",
  network: "wizard.blueprint.area.network",
  capabilities: "wizard.blueprint.area.base",
  install: "wizard.blueprint.area.base",
};

export type ChangeKind = "added" | "changed" | "removed";
export interface ChangeLine {
  kind: ChangeKind;
  text: string;
  /** An app, not one of the technical areas. */
  app: boolean;
}

/** Apps by name, everything technical by area. Paths and values stay out. */
export function changeLines(changes: BlueprintChange[] | null): ChangeLine[] {
  const lines = new Map<string, ChangeLine>();
  // The first or last app adds or removes the whole table: name its apps.
  const single = list(changes).flatMap((change) => {
    const table = change.op === "remove" ? change.before : change.after;
    return change.path === "/workloads" && isRecord(table)
      ? Object.keys(table).map((id) => ({
          op: change.op,
          path: `/workloads/${id}`,
        }))
      : [change];
  });
  for (const { op, path } of single) {
    const [area = "", id, ...rest] = path.slice(1).split("/").map(pointerToken);
    const app = area === "workloads" && id;
    const kind =
      (app && rest.length) || !["add", "remove"].includes(op)
        ? "changed"
        : op === "add"
          ? "added"
          : "removed";
    const text = app
      ? appName(id)
      : tr(AREAS[area] ?? "wizard.blueprint.area.other");
    lines.set(`${kind}:${text}`, { kind, text, app: Boolean(app) });
  }
  const order = (line: ChangeLine) =>
    ["removed", "added", "changed"].indexOf(line.kind);
  return [...lines.values()].sort(
    (a, b) => Number(b.app) - Number(a.app) || order(a) - order(b),
  );
}

export interface FieldLine {
  text: string;
  from: string;
  to: string;
  outcome: BlueprintMergedField["outcome"];
}

export function fieldLines(report: BlueprintReport): FieldLine[] {
  return list(report.update?.fields)
    .filter(({ outcome }) => outcome !== "unchanged")
    .map((field) => {
      const [workload = ""] = field.path.split("/");
      const local = field.home !== undefined;
      return {
        text: `${appName(workload)}: ${
          field.path.endsWith("/alternative")
            ? tr("wizard.blueprint.app")
            : settingName(field.path)
        }`,
        from: fieldValue(
          field.path,
          local ? field.home : field.incoming,
          local,
        ),
        to: fieldValue(field.path, field.result, field.owner === "home"),
        outcome: field.outcome,
      };
    });
}
