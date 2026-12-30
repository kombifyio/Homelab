import { isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  list,
  type BlueprintIssue,
  type BlueprintReport,
  type BlueprintChoice,
  type BlueprintSeverity,
  type BlueprintRepair,
} from "#lib/api/blueprintReport.js";
import { buttonPatch } from "#lib/wizard/blueprintRepairs.js";
import { appName, rightText, settingName, serverName } from "./names.js";
import { fieldValue } from "./changes.js";
import { type Action, actionsOf, omissionsOf, levelsOf } from "./actions.js";
export interface Decision {
  key: string;
  severity: BlueprintSeverity;
  title: string;
  detail?: string;
  /** Setup depths a repair would set, before and after. */
  levels: { app: string; from: string; to: string }[];
  /** The two sides of a value this home and the blueprint both changed. */
  sides?: { mine: string; blueprint: string };
  actions: Action[];
  guidance: string[];
}

export interface DecisionGroup {
  key: string;
  title: string;
  help?: string;
  decisions: Decision[];
  /** Leaving something out settles all of it, so it is offered once. */
  omissions: Action[];
}

const ISSUE_TEXT: Record<string, MessageKey> = {
  setup_prerequisite_missing: "wizard.blueprint.issue.setupConflict",
  setup_prerequisite_alternative: "wizard.blueprint.issue.setupConflict",
  setup_action_missing: "wizard.blueprint.issue.setupConflict",
  setup_dependency_cycle: "wizard.blueprint.issue.setupConflict",
  setup_prerequisite_level: "wizard.blueprint.issue.setup",
  setup_level_below_minimum: "wizard.blueprint.issue.setup",
  setup_override_not_applicable: "wizard.blueprint.issue.setupOverride",
  retired_choice: "wizard.blueprint.issue.retired",
  retired_in_use: "wizard.blueprint.issue.retiredInUse",
  separation_required: "wizard.blueprint.issue.separation",
  colocation_not_permitted: "wizard.blueprint.issue.separation",
  colocation_unconfirmed: "wizard.blueprint.issue.colocation",
  placement_required: "wizard.blueprint.issue.placement",
  placement_unknown: "wizard.blueprint.issue.placement",
  locality_unsupported: "wizard.blueprint.issue.locality",
  role_unbound: "wizard.blueprint.issue.role",
  recorded_only_selection: "wizard.blueprint.issue.notOffered",
  alternative_conflict: "wizard.blueprint.issue.alternative",
  mandatory_omitted: "wizard.blueprint.issue.mandatory",
  mandatory_missing: "wizard.blueprint.issue.mandatory",
  domain_required: "wizard.blueprint.issue.domain",
  kit_conflict: "wizard.blueprint.issue.kit",
  local_topology_conflict: "wizard.blueprint.issue.topology",
  unknown_group: "wizard.blueprint.issue.release",
  catalog_facts_mismatch: "wizard.blueprint.issue.release",
  catalog_mismatch: "wizard.blueprint.issue.release",
  inventory_missing: "wizard.blueprint.issue.measure",
  capacity_unavailable: "wizard.blueprint.issue.measure",
  node_capacity: "wizard.blueprint.issue.capacity",
  measured_peak_exceeds_node: "wizard.blueprint.issue.capacity",
  baseline_unresolved: "wizard.blueprint.issue.unconfirmed",
  feasibility_unverified: "wizard.blueprint.issue.unconfirmed",
  gap_not_acceptable: "wizard.blueprint.issue.gapWithdrawn",
  publication_unavailable: "wizard.blueprint.issue.publicationUnavailable",
  publication_not_found: "wizard.blueprint.issue.publicationNotFound",
  publication_mismatch: "wizard.blueprint.issue.publicationMismatch",
  publication_revoked: "wizard.blueprint.issue.publicationRevoked",
  publication_withdrawn: "wizard.blueprint.issue.publicationWithdrawn",
  publication_stale: "wizard.blueprint.issue.publicationStale",
  publication_unreleased: "wizard.blueprint.issue.publicationUnreleased",
};

const FALLBACK_TEXT: Record<BlueprintSeverity, MessageKey> = {
  blocked: "wizard.blueprint.issue.blocked",
  evidence: "wizard.blueprint.issue.measure",
  decision: "wizard.blueprint.issue.decision",
};

const GUIDANCE: Record<string, MessageKey> = {
  measure_node: "wizard.blueprint.guide.measure",
  measure_usage: "wizard.blueprint.guide.measure",
  observe_system: "wizard.blueprint.guide.measure",
  review_feasibility: "wizard.blueprint.guide.measure",
  review_existing_home: "wizard.blueprint.guide.measure",
  other_node: "wizard.blueprint.guide.otherServer",
  separate_node: "wizard.blueprint.guide.addServer",
  set_domain: "wizard.blueprint.guide.domain",
  place: "wizard.blueprint.guide.place",
  bind_role: "wizard.blueprint.guide.role",
  use_matching_release: "wizard.blueprint.guide.export",
  export_again: "wizard.blueprint.guide.export",
  match_existing_home: "wizard.blueprint.guide.existing",
  use_existing_kit: "wizard.blueprint.guide.existing",
  migrate_application: "wizard.blueprint.guide.migrate",
  resolve_local_setting: "wizard.blueprint.guide.setting",
};
const consentIds = (issue: BlueprintIssue) =>
  list(issue.repairs)
    .flatMap(buttonPatch)
    .flatMap(({ path, value }) =>
      path === "/consents/-" ? [String(value)] : [],
    );

function decisionText(
  issue: BlueprintIssue,
  app: string,
  newHome: boolean,
  workload?: string,
): Pick<Decision, "title" | "detail"> {
  const params = {
    app,
    server: serverName(issue.nodeRef, newHome),
  };
  if (issue.code === "consent_required") {
    const [id] = consentIds(issue);
    if (id) {
      const right = rightText(id, issue.axis ?? "", workload);
      return { title: right.text, detail: right.detail };
    }
  }
  if (issue.code === "merge_conflict")
    return {
      title: tr("wizard.blueprint.issue.merge", {
        app,
        setting: settingName(issue.axis ?? ""),
      }),
    };
  if (
    issue.severity === "blocked" &&
    /^(cpu|ram|storage)/i.test(issue.axis ?? "")
  )
    return { title: tr("wizard.blueprint.issue.capacity", params) };
  return {
    title: tr(ISSUE_TEXT[issue.code] ?? FALLBACK_TEXT[issue.severity], params),
  };
}

export function decisionGroups(report: BlueprintReport): DecisionGroup[] {
  const choices = list(report.choices);
  const fields = list(report.update?.fields);
  const seenActions = new Set<string>();
  const seenOmissions = new Set<string>();

  const group = (
    key: string,
    title: string,
    issues: BlueprintIssue[],
    choice?: BlueprintChoice,
  ): DecisionGroup => {
    const decisions = new Map<string, Decision>();
    issues.forEach((issue, index) => {
      const repairs = list(issue.repairs);
      const text = decisionText(issue, title, report.newHome, choice?.workload);
      const levels = levelsOf(repairs, choices);
      const field = fields.find(({ path }) => path === issue.axis);
      const guidance = repairs
        .filter((repair) => !buttonPatch(repair).length)
        .map((repair) => guidanceText(repair));
      const actions = actionsOf(repairs, seenActions);
      // Two findings with one remedy are one decision; every consent is its own.
      const same = JSON.stringify([text, levels, consentIds(issue)]);
      const known = decisions.get(same);
      if (known) {
        known.actions.push(...actions);
        known.guidance = [...new Set([...known.guidance, ...guidance])];
        if (issue.severity === "blocked") known.severity = "blocked";
        return;
      }
      decisions.set(same, {
        key: `${key}:${index}`,
        severity: issue.severity,
        ...text,
        levels,
        sides:
          issue.code === "merge_conflict" && field
            ? {
                mine: fieldValue(field.path, field.home, true),
                blueprint: fieldValue(field.path, field.incoming, false),
              }
            : undefined,
        actions,
        guidance: [...new Set(guidance)],
      });
    });
    const helpKey = choice
      ? `wizard.catalog.${choice.group}.${choice.workload.slice(choice.group.length + 1)}.help`
      : "";
    return {
      key,
      title,
      help: isMessageKey(helpKey) ? tr(helpKey) : undefined,
      decisions: [...decisions.values()],
      omissions: omissionsOf(issues, seenOmissions),
    };
  };

  return [
    group("home", tr("wizard.blueprint.homelab"), list(report.issues)),
    ...choices.map((choice) =>
      group(
        choice.workload,
        appName(choice.workload, choice.group),
        list(choice.issues),
        choice,
      ),
    ),
  ].filter(({ decisions }) => decisions.length > 0);
}

function guidanceText(repair: BlueprintRepair): string {
  const place = list(repair.patch).find(
    ({ op, path }) => op === "add" && path.startsWith("/placements/"),
  );
  if (repair.kind === "place" && typeof place?.value === "string")
    return tr("wizard.blueprint.guide.placeOn", { server: place.value });
  return tr(GUIDANCE[repair.kind] ?? "wizard.blueprint.guide.other");
}
