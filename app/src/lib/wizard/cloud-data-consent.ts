import type {
  LayoutRecommendationAcceptance,
  LayoutRecommendationView,
} from "#lib/api/layout.js";

/**
 * One Modern Homelab Cloud placement of an app that keeps data. The person
 * decides with one switch, "Keep {app}'s data on {server}", off by default.
 */
export interface CloudDataPlacement {
  /**
   * This decision: the recommendation, its deployment, the server and the
   * app. Consent given for one key is never read for another, so a replaced
   * recommendation, another server or another app starts off.
   */
  key: string;
  /** The same deployment, server and app in any recommendation. */
  placement: string;
  /** The placed workload; the ID the run names in cloud_data_consent. */
  workload: string;
  /** The use case it belongs to; the key of a "Choose another server" pin. */
  goal: string;
  app: string;
  server: string;
  /** The Home server of the same deployment the use case goes to without consent. */
  homeServerId?: string;
}

/** The Cloud placements that keep data in a recommendation. */
export function cloudDataPlacements(
  view: LayoutRecommendationView | undefined,
): CloudDataPlacement[] {
  if (!view) return [];
  return view.assignments
    .filter((assignment) => assignment.cloud_data)
    .map((assignment) => {
      const cloud = view.nodes.find((node) => node.id === assignment.node_id);
      const home = view.nodes
        .filter(
          (node) =>
            node.id !== assignment.node_id &&
            !node.planned &&
            Boolean(cloud?.stack_id) &&
            node.stack_id === cloud?.stack_id,
        )
        .sort(
          (a, b) => Number(Boolean(b.primary)) - Number(Boolean(a.primary)),
        )[0];
      const placement = JSON.stringify([
        view.target?.stack_id ?? "",
        cloud?.stack_id ?? "",
        assignment.node_id,
        assignment.workload,
        [...(assignment.workloads ?? [])].sort(),
        assignment.title,
      ]);
      return {
        key: JSON.stringify([view.id ?? "", view.proposal_digest ?? "", placement]),
        placement,
        workload: assignment.workload,
        goal: assignment.goal,
        app: assignment.title || assignment.workload,
        server: assignment.node_name || cloud?.name || assignment.node_id,
        homeServerId: home?.id,
      };
    });
}

/** The acceptance with the consent the person gave for the shown placements. */
export function withCloudDataConsent(
  acceptance: LayoutRecommendationAcceptance | undefined,
  placements: CloudDataPlacement[],
  keep: Record<string, boolean>,
): LayoutRecommendationAcceptance | undefined {
  if (!acceptance) return undefined;
  const consented = placements
    .filter((placement) => keep[placement.key])
    .map((placement) => placement.workload)
    .sort();
  return consented.length
    ? { ...acceptance, cloud_data_consent: consented }
    : acceptance;
}

/** What confirm does with the Cloud placements left without consent. */
export type CloudDataHomeAsk =
  /** None: the run can be sent as it is. */
  | { kind: "none" }
  /** These use cases go to their Home server; the question is asked again. */
  | { kind: "pin"; pins: Record<string, string> }
  /** A placement without consent has no Home server to go to. */
  | { kind: "no-home" };

/**
 * The "Choose another server" pins that send every placement without consent
 * to its Home server. A placement already pinned there that is still on the
 * Cloud (the planner did not follow the pin) has no way home either.
 */
export function homeAskWithoutConsent(
  placements: CloudDataPlacement[],
  keep: Record<string, boolean>,
  pins: Record<string, string>,
): CloudDataHomeAsk {
  const next: Record<string, string> = {};
  for (const placement of placements) {
    if (keep[placement.key]) continue;
    if (
      !placement.homeServerId ||
      pins[placement.goal] === placement.homeServerId
    )
      return { kind: "no-home" };
    next[placement.goal] = placement.homeServerId;
  }
  return Object.keys(next).length > 0
    ? { kind: "pin", pins: next }
    : { kind: "none" };
}
