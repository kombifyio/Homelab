import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  list,
  type BlueprintReport,
  type BlueprintGap,
} from "#lib/api/blueprintReport.js";
import { actionsOf, type Action } from "./actions.js";
import { appName, moduleName, serverName } from "./names.js";
const GAP_TEXT: Record<string, MessageKey> = {
  install_unproven: "wizard.blueprint.gap.install",
  verify_unproven: "wizard.blueprint.gap.verify",
  backup_unproven: "wizard.blueprint.gap.backup",
  restore_unproven: "wizard.blueprint.gap.restore",
  configuration_unproven: "wizard.blueprint.gap.configuration",
  phase_peak_unmeasured: "wizard.blueprint.gap.peak",
  phase_peak_other_release: "wizard.blueprint.gap.peakRelease",
  phase_peak_release_unknown: "wizard.blueprint.gap.peakRelease",
  historical_peaks: "wizard.blueprint.gap.peakRelease",
  concurrent_load_incomplete: "wizard.blueprint.gap.peak",
  architecture_unobserved: "wizard.blueprint.gap.server",
  system_unobserved: "wizard.blueprint.gap.server",
  capacity_unmeasured: "wizard.blueprint.gap.server",
  concurrent_usage_unknown: "wizard.blueprint.gap.usage",
  baseline_unresolved: "wizard.blueprint.gap.usage",
  platform_unproven: "wizard.blueprint.gap.platform",
  storage_headroom_exceeded: "wizard.blueprint.gap.headroom",
  cpu_headroom_exceeded: "wizard.blueprint.gap.headroom",
  memory_headroom_exceeded: "wizard.blueprint.gap.headroom",
};

export interface GapLine {
  text: string;
  accepted: boolean;
  actions: Action[];
}
export interface GapGroup {
  key: string;
  title: string;
  gaps: GapLine[];
}

export function gapGroups(report: BlueprintReport): GapGroup[] {
  const seen = new Set<string>();
  const group = (
    key: string,
    title: string,
    gaps: BlueprintGap[],
    parts: Record<string, string[] | null> = {},
  ): GapGroup => {
    const lines = new Map<string, GapLine>();
    const peers = gaps
      .filter(({ code }) => code === "interaction_unproven")
      .map(({ id }) => appName(id.split(":")[4] ?? ""));
    for (const gap of gaps) {
      const text =
        gap.code === "interaction_unproven"
          ? tr("wizard.blueprint.gap.interaction", {
              apps: [...new Set(peers)].join(", "),
            })
          : tr(GAP_TEXT[gap.code] ?? "wizard.blueprint.gap.other", {
              part: list(parts[gap.code])
                .concat(gap.id.split(":")[4] ?? [])
                .map(moduleName)
                .join(", "),
            });
      const actions =
        gap.acceptance === "allowed" ? actionsOf(gap.repairs, seen) : [];
      const accepted = gap.acceptance === "accepted";
      const line = lines.get(`${accepted}:${text}`);
      if (line) line.actions.push(...actions);
      else lines.set(`${accepted}:${text}`, { text, accepted, actions });
    }
    return { key, title, gaps: [...lines.values()] };
  };

  const servers = new Map<string, BlueprintGap[]>();
  for (const { nodeRef, gaps } of [
    ...list(report.fit?.platforms),
    ...list(report.fit?.load),
  ])
    servers.set(nodeRef, [...(servers.get(nodeRef) ?? []), ...list(gaps)]);
  const partsOn = (server: string) => {
    const load = list(report.fit?.load).find(
      ({ nodeRef }) => nodeRef === server,
    );
    return {
      concurrent_load_incomplete: load?.unmeasured ?? null,
      historical_peaks: load?.historical ?? null,
    };
  };
  return [
    ...[...servers].map(([server, gaps]) =>
      group(
        `server:${server}`,
        serverName(server, report.newHome),
        gaps,
        partsOn(server),
      ),
    ),
    ...list(report.choices).map((choice) =>
      group(
        `app:${choice.workload}`,
        appName(choice.workload, choice.group),
        list(choice.fit?.gaps),
      ),
    ),
  ].filter(({ gaps }) => gaps.length > 0);
}
export const supportKeys: Record<string, MessageKey> = {
  supported: "wizard.blueprint.support.supported",
  "compatible-by-composition": "wizard.blueprint.support.compatible",
  unverified: "wizard.blueprint.support.unverified",
  incompatible: "wizard.blueprint.support.incompatible",
};
