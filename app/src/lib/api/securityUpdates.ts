import { fetchApi } from "./client";

/**
 * The customer's security-update authorization (platform-d298i3): which
 * security updates kombify may apply on the customer's behalf. Staged: no
 * tier lets kombify act on a server until its Terms text is legally
 * approved, which `remote_action` reports.
 */
export type SecurityUpdateTier =
  | "off"
  | "advisory_only"
  | "automatic_checked_fixes"
  | "opt_out_cvss7"
  | "break_glass";

export type SelectableSecurityUpdateTier = Extract<
  SecurityUpdateTier,
  "off" | "advisory_only" | "automatic_checked_fixes"
>;

export interface SecurityUpdatePolicyScope {
  tier: SelectableSecurityUpdateTier;
  set_by?: string;
  set_at?: string;
}

export interface SecurityUpdatePolicy {
  server_id?: string;
  tenant_default: SecurityUpdatePolicyScope;
  override?: SecurityUpdatePolicyScope;
  effective: SelectableSecurityUpdateTier;
  remote_action: { admitted: boolean; reason?: string };
  tiers: {
    tier: SecurityUpdateTier;
    selectable: boolean;
    remote_action: boolean;
    legal_approval?: string;
  }[];
}

export async function getSecurityUpdatePolicy(): Promise<SecurityUpdatePolicy> {
  const res = await fetchApi<SecurityUpdatePolicy>(
    "/api/v1/security-update-policy",
  );
  return res.data;
}

export async function setSecurityUpdatePolicy(
  tier: SelectableSecurityUpdateTier | "inherit",
): Promise<SecurityUpdatePolicy> {
  const res = await fetchApi<SecurityUpdatePolicy>(
    "/api/v1/security-update-policy",
    { method: "PUT", body: JSON.stringify({ tier }) },
  );
  return res.data;
}
