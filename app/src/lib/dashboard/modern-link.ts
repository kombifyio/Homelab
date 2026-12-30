import type { KitDeploymentFederationLink } from "#lib/api/stacks.js";
import { tr } from "#lib/i18n.svelte.js";
import { modernFailureText } from "#lib/wizard/modern-rollout.js";

/** One line under the homelab title (S7), in the shared state vocabulary. */
export interface ModernLinkLine {
  kind: "success" | "loading" | "error" | "empty";
  title: string;
  description?: string;
  /** The button that starts the confirmation at home again (S6a2). */
  action?: string;
}

// A rollout can restore a changed binding, update a node or bring back a
// kernel link after a reboot. Renewal itself never binds a new address.
const ROLLOUT_AGAIN = new Set([
  "link_apply_required",
  "modern_node_mismatch",
  "modern_cloud_address_changed",
  "stackkits_link_unavailable",
]);

function reasonText(link: KitDeploymentFederationLink): string {
  const server = link.server_name;
  switch (link.reason_code) {
    case "server_offline":
      return server
        ? tr("stack.link.reason.offline", { server })
        : tr("stack.link.help.other.step");
    case "lease_lapsed":
      return tr("stack.link.reason.leaseLapsed");
    case "modern_cloud_no_public_address":
      return tr("stack.link.reason.addressUnavailable");
    case "member_revoked":
      return tr("stack.link.reason.revoked");
  }
  if (ROLLOUT_AGAIN.has(link.reason_code))
    return tr("stack.link.reason.rollout");
  const named = server
    ? modernFailureText(
        { reason: link.reason_code, nodeRef: "", serverIds: [] },
        [server],
      )
    : "";
  return named || tr("stack.link.help.other.step");
}

/** The header line for a Modern Homelab's connection; null for every other kit. */
export function modernLinkLine(
  link: KitDeploymentFederationLink | undefined,
): ModernLinkLine | null {
  switch (link?.status) {
    case "connected":
      return { kind: "success", title: tr("stack.link.status.connected") };
    case "checking":
      return { kind: "loading", title: tr("stack.link.status.checking") };
    case "disconnected":
      return {
        kind: "error",
        title: tr("stack.link.status.disconnected"),
        description: reasonText(link),
      };
    case "needs_person":
      return {
        kind: "error",
        title: tr("stack.link.status.needsYou"),
        description: reasonText(link),
      };
  }
  return null;
}

// Why the last confirmation at home ended (S6a2), as one short sentence.
function confirmReason(
  reason: string | undefined,
  server: string | undefined,
): string | undefined {
  switch (reason) {
    case undefined:
    case "":
      return undefined;
    case "member_confirmation_no_passkey":
      return tr("stack.link.confirm.noPasskey");
    case "member_confirmation_not_approved":
      return tr("stack.link.confirm.notApproved");
    case "member_confirmation_server_unreachable":
      return server
        ? tr("stack.link.reason.offline", { server })
        : tr("stack.link.help.other.step");
    case "guard_update_required":
      return server
        ? tr("stack.link.failed.guard", { server })
        : tr("stack.link.help.guard.title");
    case "member_revoked":
      return tr("stack.link.reason.revoked");
  }
  return tr("stack.link.confirm.failed");
}

/**
 * The Cloud server's confirmation at home, the first stage of the header's
 * two: "Confirm on your home server" with the code while the home server
 * waits, a start button otherwise. Null once it is joined (the link line
 * then says connected) or for every other kit.
 */
export function modernMemberLine(
  link: KitDeploymentFederationLink | undefined,
): ModernLinkLine | null {
  const member = link?.member;
  switch (member?.state) {
    case "awaiting_approval":
      return {
        kind: "loading",
        title: tr("stack.link.confirmAtHome"),
        description: member.code
          ? tr("stack.link.confirm.code", { code: member.code })
          : undefined,
      };
    case "confirming":
    case "installed":
      return { kind: "loading", title: tr("stack.link.connecting") };
    case "waiting": {
      const reason = confirmReason(member.reason_code, member.server_name);
      return {
        kind: "empty",
        title: tr("stack.link.confirmAtHome"),
        description: reason,
        action: reason
          ? tr("stack.link.confirm.again")
          : tr("stack.link.confirm.start"),
      };
    }
  }
  return null;
}

/**
 * The header lines of one Modern Homelab: the confirmation while the Cloud
 * server is not confirmed, then the connection. A connected link waits behind
 * an open confirmation; a link problem is shown beside it.
 */
export function modernHeaderLines(
  link: KitDeploymentFederationLink | undefined,
): ModernLinkLine[] {
  const member = modernMemberLine(link);
  const connection = modernLinkLine(link);
  const lines: ModernLinkLine[] = [];
  if (member) lines.push(member);
  if (connection && !(member && link?.status === "connected"))
    lines.push(connection);
  return lines;
}
