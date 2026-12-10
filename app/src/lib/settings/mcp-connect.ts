// Where an own AI agent connects over MCP, by how this Homelab runs (blueprint §3.2, §3.3;
// workspace DATA-ARCHITECTURE.md §5). Settings only shows the ways in: nothing here connects an
// agent, creates an external-agent profile or changes the account's AI use choice.
//
// - Hosted (SaaS) Homelab: the kombify connector at api.kombify.io, where every client signs in
//   itself with the kombify account (OAuth).
// - Self-hosted and linked to kombify Cloud: the kombify connector plus the local ways in.
// - Self-hosted, not linked: only the local ways in, this Homelab's own `/api/v1/mcp` and the
//   `stackkit` connector (`stackkit-mcp`, docs/agent/stackkit-mcp.md).
// - Full Local (`loc=local`): only the local ways in, whatever else is true, and no claim of a
//   cloud connection: nothing goes through kombify Cloud.

/** The kombify MCP connector; the same address kombify Cloud shows. */
export const CLOUD_MCP_ADDRESS = "https://api.kombify.io/mcp";

/** Homelab Runtime's own product MCP on this installation. */
export const HOMELAB_MCP_PATH = "/api/v1/mcp";

/** The documented single local `stackkit` connection (docs/agent/stackkit-mcp.md, "Client Examples"). */
export const STACKKIT_MCP_COMMAND =
  "claude mcp add stackkit -- stackkit-mcp --mode docs,local,server,actions";

export type McpReach = "cloud" | "cloud-and-local" | "local" | "full-local";

export function mcpReach(input: {
  deploymentMode: "saas" | "self-hosted";
  cloudLinked: boolean;
  fullLocal: boolean;
}): McpReach {
  if (input.fullLocal) return "full-local";
  if (input.deploymentMode === "saas") return "cloud";
  return input.cloudLinked ? "cloud-and-local" : "local";
}

export const reachesCloud = (reach: McpReach): boolean =>
  reach === "cloud" || reach === "cloud-and-local";

export const reachesLocal = (reach: McpReach): boolean => reach !== "cloud";

/**
 * Starter prompts per reach: Paperwork tables and views and personal dashboards
 * (`dashboard.view.*`) exist only through the kombify connector, so a local-only
 * Homelab offers the Homelab prompt alone.
 */
export function starterPromptIds(
  reach: McpReach,
): readonly ("homelab" | "paperwork" | "dashboard")[] {
  return reachesCloud(reach)
    ? ["homelab", "paperwork", "dashboard"]
    : ["homelab"];
}
