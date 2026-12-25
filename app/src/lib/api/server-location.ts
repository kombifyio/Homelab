import { fetchApi } from "./client";
import type { ServerLocationClass } from "./tunnel";

export interface ServerLocationResult {
  server_id: string;
  environment_class: ServerLocationClass | "unknown";
  offering: string;
  evidence_ref?: string;
}

/**
 * Declare whether a self-owned server runs at home ("local") or in the cloud ("cloud").
 */
export async function setServerLocation(
  serverId: string,
  environmentClass: ServerLocationClass,
): Promise<ServerLocationResult> {
  const response = await fetchApi<ServerLocationResult>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/location`,
    {
      method: "PUT",
      body: JSON.stringify({ environment_class: environmentClass }),
    },
  );
  return response.data;
}
