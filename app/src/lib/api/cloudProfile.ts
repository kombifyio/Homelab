/**
 * The detail level the person chose in the kombify Cloud account setup, read
 * through the Gateway's `/v1/cloud` route (Cloud `/api/v1/profile`) with the
 * signed-in user's own Gateway token. Without a token (self-hosted Homelab,
 * signed-out session) or a reachable Cloud it reads as unknown.
 */
import { getGatewayToken } from "#lib/auth/gateway-auth.js";
import type { SelfDisclosureExperience } from "./operatorProfile.js";
import { connectGatewayOrigin } from "./connectDevices";

const LEVELS: readonly SelfDisclosureExperience[] = [
  "hands-off",
  "guided",
  "curious",
  "techie",
  "expert",
];

interface CloudProfileDeps {
  fetchImpl?: typeof fetch;
  getToken?: () => Promise<string>;
}

export async function readCloudExperienceLevel(
  deps: CloudProfileDeps = {},
): Promise<SelfDisclosureExperience | null> {
  let token: string;
  try {
    token = await (deps.getToken ?? getGatewayToken)();
  } catch {
    return null;
  }
  if (!token) return null;
  try {
    const response = await (deps.fetchImpl ?? fetch)(
      `${connectGatewayOrigin()}/v1/cloud/profile`,
      {
        method: "GET",
        headers: {
          Authorization: `Bearer ${token}`,
          Accept: "application/json",
        },
      },
    );
    if (!response.ok) return null;
    const body = (await response.json().catch(() => null)) as {
      experienceLevel?: unknown;
    } | null;
    return LEVELS.find((level) => level === body?.experienceLevel) ?? null;
  } catch {
    return null;
  }
}

/**
 * Stores the detail level in the person's kombify Cloud profile (Cloud
 * `PATCH /api/v1/profile`, which accepts `experienceLevel`), through the same
 * Gateway route. True when Cloud took it; false when there is no token, no
 * reachable Cloud or a refusal, so the caller can keep the answer elsewhere.
 */
export async function writeCloudExperienceLevel(
  level: SelfDisclosureExperience,
  deps: CloudProfileDeps = {},
): Promise<boolean> {
  let token: string;
  try {
    token = await (deps.getToken ?? getGatewayToken)();
  } catch {
    return false;
  }
  if (!token) return false;
  try {
    const response = await (deps.fetchImpl ?? fetch)(
      `${connectGatewayOrigin()}/v1/cloud/profile`,
      {
        method: "PATCH",
        headers: {
          Authorization: `Bearer ${token}`,
          Accept: "application/json",
          "Content-Type": "application/json",
        },
        body: JSON.stringify({ experienceLevel: level }),
      },
    );
    if (!response.ok) return false;
    const body = (await response.json().catch(() => null)) as {
      experienceLevel?: unknown;
    } | null;
    return body?.experienceLevel === level;
  } catch {
    return false;
  }
}
