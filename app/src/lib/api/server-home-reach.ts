import { fetchApi } from "./client";
import { withConfirmedAddress } from "./homelabAddress";

/** Where a home is reached: only in its own network, or also on the go. */
export type HomeReachTarget = "home" | "away";

export interface HomeReachChange {
  job_id: string;
  target: HomeReachTarget;
  state: "running" | "done" | "not_changed" | "unfinished" | "way_in_missing";
  /** Why it got no further (pkg/stackkitcommand home_reach.go, pkg/jobs). */
  reason_code?: string;
  /** This switch takes an earlier one back, so there is no way back from it. */
  gives_up?: boolean;
}

export interface ServerHomeReach {
  server_id: string;
  support: "available" | "update_required" | "offline" | "not_applicable";
  reach?: HomeReachTarget;
  /** <base>.kombify.me, or lab.home. */
  address?: string;
  /** How the person confirms the address: their kombify account, or a mail. */
  confirmed_by?: "account" | "mail";
  change?: HomeReachChange;
}

function path(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}/home-reach`;
}

function checked(answer: ServerHomeReach | undefined): ServerHomeReach {
  if (!answer || typeof answer.support !== "string") {
    throw new Error("Invalid home reach answer");
  }
  return answer;
}

export async function getHomeReach(serverId: string): Promise<ServerHomeReach> {
  return checked((await fetchApi<ServerHomeReach>(path(serverId))).data);
}

/**
 * Starts the switch. With a kombify account the address is confirmed on the
 * way; without one `email` names the address the mail was confirmed with.
 * `giveUp` first takes a switch back that did not finish.
 */
export async function changeHomeReach(
  serverId: string,
  target: HomeReachTarget,
  options: { giveUp?: boolean; email?: string } = {},
): Promise<ServerHomeReach> {
  return withConfirmedAddress(
    async (address_enrollment) =>
      checked(
        (
          await fetchApi<ServerHomeReach>(path(serverId), {
            method: "POST",
            body: JSON.stringify({
              target,
              give_up: options.giveUp,
              email: options.email,
              address_enrollment,
              owner_approved: true,
            }),
            // kombify.me or the server itself is asked on the way.
            timeoutMs: 270_000,
          })
        ).data,
      ),
    "serverHome.reach.noAddress",
  );
}
