import type {
  KitDeployment,
  StackCustodyLease,
  StackOperationsPayload,
} from "#lib/api/stacks.js";
import type { CustodyCleanupAction } from "#lib/custody/cleanup-action.js";
import type { modernHeaderLines } from "#lib/dashboard/modern-link.js";
import type { DashboardServer } from "#lib/server-card-adapter.js";

export type FailedCleanupAction = {
  lease: StackCustodyLease;
  action: CustodyCleanupAction;
};

export type DashboardFailure = NonNullable<
  StackOperationsPayload["latestFailure"]
> & {
  kit_deployment_id: string;
  kit_deployment_name: string;
};

export type DashboardOperations = Omit<
  StackOperationsPayload,
  "stack" | "servers" | "latestFailure" | "currentJob"
> & {
  stack: Omit<StackOperationsPayload["stack"], "kit_deployment_id">;
  servers: DashboardServer[];
  latestFailure?: DashboardFailure | null;
  currentJob?:
    | (NonNullable<StackOperationsPayload["currentJob"]> & {
        kit_deployment_id?: string;
      })
    | null;
};

// The stated result of the last Reconnect. A silent action is unusable: the
// operator must be able to tell "probe succeeded, machine still offline"
// apart from "nothing happened".
export type ReconnectOutcome = {
  leaseId: string;
  tone: "success" | "warning" | "error";
  title: string;
  body: string;
};

export type StackDashboardItem = KitDeployment & {
  nodes: number;
  servicesCount: number;
  created?: string;
  updated?: string;
};

export type DashboardLinkLine = ReturnType<typeof modernHeaderLines>[number] & {
  id: string;
  deploymentId: string;
};

export interface DashboardQuickAction {
  id: string;
  label: string;
  hint?: string;
  href?: string;
  onSelect?: () => void;
  qr?: string;
  testId?: string;
  anchor?: string;
}

export interface StrataRolloutSummary {
  nodeKey: string;
  label: string;
  progress: number;
}
