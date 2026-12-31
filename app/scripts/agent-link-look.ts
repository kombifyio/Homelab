// Whether the assistant may act for the owner on the look's servers
// (terminal-look.ts): each server shows another state. Asking again opens the
// confirmation, as Homelab does a moment later; the failed "look-guard-read" was
// asked only just before. Never part of a build.
import type { CanonicalAgentLink } from "../src/lib/api/registry.js";

const links: Record<string, CanonicalAgentLink> = {
  "look-guard": { state: "awaiting_confirmation" },
  "look-guard-off": {
    state: "failed",
    reason_code: "agent_link_server_offline",
  },
  "look-guard-switched": { state: "not_confirmed" },
  "look-guard-key": { state: "linked" },
  "look-leased": { state: "linked", reason_code: "agent_link_more_rights" },
  "look-own": { state: "withdrawal_open" },
  "look-guard-read": {
    state: "failed",
    reason_code: "agent_link_asked_too_often",
  },
  "look-guard-made": {
    state: "not_confirmed",
    reason_code: "agent_link_update_required",
  },
};

export function agentLinkLook(id: string, ask = false) {
  if (ask && links[id]) links[id] = { state: "awaiting_confirmation" };
  return { state: "not_configured", agent_link: links[id] };
}

/** Whether this server's last try failed only a moment ago. */
export const agentLinkTooSoon = (id: string) => id === "look-guard-read";
