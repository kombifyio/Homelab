/**
 * The account's navigation record (`navigation` of Cloud's
 * `/api/v1/overview-preferences`), read and written through the Gateway's
 * `/v1/cloud` route with the signed-in person's own Gateway token, as
 * `cloudStackIdentity.ts` does. A self-hosted Homelab has no kombify account
 * behind it: there the arrangement stays in this browser, as the dashboard
 * layout does (Homelab has no general preferences API).
 */
import { getGatewayToken } from "#lib/auth/gateway-auth.js";
import type { AccountRequest } from "#lib/rail/store.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { connectGatewayOrigin } from "./connectDevices";

export const cloudNavigationRequest: AccountRequest = async (
  method,
  path,
  { ifMatch, body },
) => {
  if (authStore.deploymentMode !== "saas") return null;
  const token = await getGatewayToken();
  const response = await fetch(`${connectGatewayOrigin()}${path}`, {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      Accept: "application/json",
      ...(body === undefined ? {} : { "Content-Type": "application/json" }),
      ...(ifMatch === undefined ? {} : { "If-Match": ifMatch }),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    cache: "no-store",
  });
  return {
    status: response.status,
    body: await response.json().catch(() => null),
  };
};
