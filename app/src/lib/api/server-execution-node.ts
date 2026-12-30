import { fetchApi } from "./client";

/** Canonical AP19.6 execution node permission modes (server_execution_node_role.go). */
export type ExecutionNodePermissionMode =
  | "supervised"
  | "edit-enabled"
  | "autonomous"
  | "full-local";

/** Canonical AP19.6 execution scopes in backend canonical order. */
export type ExecutionNodeScope =
  | "workspace.read"
  | "workspace.write"
  | "terminal.exec"
  | "network.egress"
  | "browser.control"
  | "server.dispatch"
  | "payment.authorize"
  | "artifact.publish";

export const EXECUTION_NODE_PERMISSION_MODES: readonly ExecutionNodePermissionMode[] =
  ["supervised", "edit-enabled", "autonomous", "full-local"];

export interface ExecutionNodeRoleV1 {
  schema: "kombify.execution-node-role.v1";
  serverId: string;
  displayName: string;
  enabled: boolean;
  permissionMode: ExecutionNodePermissionMode;
  grantedScopes: ExecutionNodeScope[];
  switchedBySubject: string;
  switchedAt: string;
  revision: number;
}

export interface ServerExecutionNodeRole {
  server_id: string;
  environment_id?: string;
  configured: boolean;
  enabled: boolean;
  permission_mode: ExecutionNodePermissionMode;
  granted_scopes: ExecutionNodeScope[];
  display_name?: string;
  switched_by_subject?: string;
  switched_at?: string;
  revision: number;
  role?: ExecutionNodeRoleV1;
}

export interface SetServerExecutionNodeRoleRequest {
  enabled: boolean;
  expected_revision: number;
  permission_mode?: ExecutionNodePermissionMode;
  granted_scopes?: ExecutionNodeScope[];
  display_name?: string;
}

function executionNodeRolePath(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}/execution-node-role`;
}

function checkedRole(
  answer: ServerExecutionNodeRole | undefined,
): ServerExecutionNodeRole {
  if (
    !answer ||
    typeof answer.enabled !== "boolean" ||
    typeof answer.revision !== "number"
  ) {
    throw new Error("The execution node role answer carries no valid state");
  }
  return answer;
}

export async function getServerExecutionNodeRole(
  serverId: string,
): Promise<ServerExecutionNodeRole> {
  const response = await fetchApi<ServerExecutionNodeRole>(
    executionNodeRolePath(serverId),
  );
  return checkedRole(response.data);
}

/**
 * Owner-only compare-and-set switch for the per-server AP19.6 execution node
 * role. Turning off omits permission_mode, granted_scopes and display_name so
 * existing grants stay preserved as required by the control plane.
 */
export async function setServerExecutionNodeRole(
  serverId: string,
  request: SetServerExecutionNodeRoleRequest,
): Promise<ServerExecutionNodeRole> {
  const body = request.enabled
    ? {
        enabled: true,
        expected_revision: request.expected_revision,
        permission_mode: request.permission_mode ?? "supervised",
        ...(request.granted_scopes
          ? { granted_scopes: request.granted_scopes }
          : {}),
        ...(request.display_name ? { display_name: request.display_name } : {}),
      }
    : {
        enabled: false,
        expected_revision: request.expected_revision,
      };
  const response = await fetchApi<ServerExecutionNodeRole>(
    executionNodeRolePath(serverId),
    {
      method: "PUT",
      credentials: "include",
      headers: {
        "If-Match": `"${request.expected_revision}"`,
      },
      body: JSON.stringify(body),
    },
  );
  return checkedRole(response.data);
}
