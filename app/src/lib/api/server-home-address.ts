import { fetchApi } from "./client";

export type HomeAddressState = "none" | "waiting" | "confirmed" | "open";

export interface HomeAddress {
  server_id: string;
  support: "available" | "update_required" | "offline" | "not_applicable";
  state?: HomeAddressState;
  /** Why the last step got no further (pkg/stackkitcommand home_address.go). */
  reason_code?: string;
  /** <base>.kombify.me once it belongs to this home. */
  address?: string;
  /** Where the confirmation mail went, and the name it gives this home. */
  email?: string;
  key_label?: string;
}

/**
 * What the owner's first passkey has to know about the home's address.
 * "device": the home is used only at home and this device does not open it yet.
 */
export type HomeAddressReach = "checking" | "closed" | "device" | "open";

/**
 * A home at a kombify.me address signs in at a name that exists only while the
 * address is open. Asked for earlier, a network can remember for half an hour
 * that it does not exist.
 */
export function signInNeedsOpenAddress(origin: string | undefined): boolean {
  try {
    return /\.(kombifyid\.com|kombify\.me)$/.test(new URL(origin ?? "").hostname);
  } catch {
    return false;
  }
}

function path(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}/home-address`;
}

function checked(answer: HomeAddress | undefined): HomeAddress {
  if (!answer || typeof answer.support !== "string") {
    throw new Error("Invalid home address answer");
  }
  return answer;
}

// The server itself is asked and asks kombify.me, so every call waits longer
// than a stored read.
export async function getHomeAddress(serverId: string): Promise<HomeAddress> {
  return checked(
    (await fetchApi<HomeAddress>(path(serverId), { timeoutMs: 150_000 })).data,
  );
}

async function change(
  serverId: string,
  body: {
    action: "request" | "open" | "withdraw" | "home_only";
    email?: string;
    homelab_name?: string;
    language?: string;
  },
): Promise<HomeAddress> {
  return checked(
    (
      await fetchApi<HomeAddress>(path(serverId), {
        method: "POST",
        body: JSON.stringify({ ...body, owner_approved: true }),
        timeoutMs: 480_000,
      })
    ).data,
  );
}

/** Sends the confirmation mail; another address takes the place of the first. */
export const requestHomeAddress = (
  serverId: string,
  email: string,
  homelabName: string,
  language: string,
) => change(serverId, { action: "request", email, homelab_name: homelabName, language });

/** Makes the finished home reachable at its address. */
export const openHomeAddress = (serverId: string) => change(serverId, { action: "open" });

/** Gives an address back that no homelab uses. */
export const withdrawHomeAddress = (serverId: string) => change(serverId, { action: "withdraw" });

/** Switches a newly created Proxmox VE guest awaiting its kombify.me address to home-only. */
export const useHomeOnlyAddress = (serverId: string) => change(serverId, { action: "home_only" });
