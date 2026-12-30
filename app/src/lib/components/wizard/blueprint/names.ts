import { isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
import { useCaseTitle } from "#lib/wizard/creationGoalText.js";
import { isLevel } from "#lib/wizard/blueprintRepairs.js";
/*
 * What the report says in the reader's words. The compiler's own messages and
 * the values of this home never reach the screen: texts come from known codes,
 * names from catalog ids.
 */
const humanize = (id: string) =>
  id.replaceAll(/[-_]+/g, " ").replace(/^./, (first) => first.toUpperCase());

/** `photos-kiosk` is the photos extra `kiosk`; the catalog names it. */
export function appName(workload: string, group = ""): string {
  const base = group || workload.split("-")[0]!;
  if (workload === group) return groupName(group);
  if (workload.startsWith(`${base}-`)) {
    const key = `wizard.catalog.${base}.${workload.slice(base.length + 1)}.title`;
    if (isMessageKey(key)) return tr(key);
  }
  return groupName(workload);
}

export function groupName(group: string): string {
  const title = useCaseTitle(group);
  if (title !== group) return title;
  const key = `wizard.preview.${group}.title`;
  return isMessageKey(key) ? tr(key) : humanize(group);
}

export function serverName(ref: string | undefined, newHome: boolean) {
  return !ref || (newHome && ref === "home")
    ? tr("wizard.blueprint.server")
    : tr("wizard.blueprint.serverNamed", { server: ref });
}

export function roleName(role: string): string {
  const key = `wizard.blueprint.roles.${role}`;
  return isMessageKey(key) ? tr(key) : humanize(role);
}

export const productName = humanize;

export const moduleName = (id: string) =>
  humanize(id.replace(/^stackkits-/, "").replace(/-runtime$/, ""));

export function levelName(level: string | undefined): string {
  return isLevel(level)
    ? tr(`wizard.bootstrapLevels.level.${level}` as MessageKey)
    : tr("wizard.blueprint.unknown");
}

export function settingName(ref: string): string {
  const [group = "", ...rest] = ref.replace("/settings/", "/").split("/");
  const id = rest.join("/");
  const key = `wizard.catalog.${group}.${id}.title`;
  if (isMessageKey(key)) return tr(key);
  if (id === "setup-level") return tr("wizard.bootstrapLevels.title");
  return tr("wizard.blueprint.setting");
}

export interface RightText {
  text: string;
  /** Who gets in, or which part asks: tells two alike rights apart. */
  detail?: string;
}

/** A right in words, read from its id. */
export function rightText(
  id: string,
  kind: string,
  workload: string | undefined,
): RightText {
  const parts = id.split(":");
  const app = workload ? appName(workload) : tr("wizard.blueprint.homelab");
  const part = parts[2] ? moduleName(parts[2]) : undefined;
  switch (kind) {
    case "access": {
      const exposure = parts[2];
      const auth = parts.slice(3).join(":");
      return {
        text: tr(
          exposure === "public"
            ? "wizard.blueprint.right.accessPublic"
            : "wizard.blueprint.right.accessPrivate",
          { app },
        ),
        detail: tr(
          auth === "human+device"
            ? "wizard.blueprint.right.authDevice"
            : auth === "human"
              ? "wizard.blueprint.right.authHuman"
              : auth === "none" || auth === ""
                ? "wizard.blueprint.right.authNone"
                : "wizard.blueprint.right.authOther",
        ),
      };
    }
    case "setup":
      return {
        text: tr("wizard.blueprint.right.setup", {
          app: appName(parts[1] ?? workload ?? ""),
          level: levelName(parts[2]),
        }),
      };
    case "data-sharing":
      return parts[2] === "cloud-copy"
        ? { text: tr("wizard.blueprint.right.cloudCopy", { app }) }
        : {
            text: tr("wizard.blueprint.right.dataSharing", {
              app,
              peer: appName(parts[3] ?? ""),
            }),
            detail: part,
          };
    case "listener":
      return {
        text: tr("wizard.blueprint.right.listener", {
          app,
          port: parts[3] ?? "",
        }),
        detail: part,
      };
    case "device":
      return parts[2] === "accelerator"
        ? { text: tr("wizard.blueprint.right.graphics", { app }) }
        : {
            text: tr("wizard.blueprint.right.device", { app }),
            detail:
              parts[3] === "passthrough" ? part : `${part ?? ""}: ${parts[3]}`,
          };
    case "egress":
      return {
        text: tr("wizard.blueprint.right.egress", { app }),
        detail: part,
      };
    case "host-network":
      return {
        text: tr("wizard.blueprint.right.hostNetwork", { app }),
        detail: part,
      };
    case "container-control":
      return {
        text: tr("wizard.blueprint.right.containers", { app }),
        detail: part,
      };
    default:
      return { text: tr("wizard.blueprint.right.other", { app }) };
  }
}
