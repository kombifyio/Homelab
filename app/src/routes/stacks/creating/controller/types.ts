import { RUNTIME_TASKS } from "#lib/wizard/index.js";
import type {
  DegradedComponent,
  DegradedRepairStatus,
} from "../creation-results.js";
import type { OwnerProgress } from "#lib/wizard/index.js";

export type RepairTracker = {
  status: DegradedRepairStatus | "requesting" | "denied";
  jobId?: string;
  message?: string;
};

export type DegradedComponentView = DegradedComponent & {
  repairStatus?: DegradedRepairStatus;
  repairRequesting: boolean;
  repairMessage?: string;
};

export type OwnerSeedSummary = {
  email?: string;
  username?: string;
  displayName?: string;
  source?: string;
};

export type LanBridge = {
  url: string;
  pin: string;
};

export type ReportedOwnerProgress = {
  jobId: string;
  progress: OwnerProgress;
};

export type ConnectionIssue = "" | "offline" | "auth";

export const runtimeTaskIds = new Set(RUNTIME_TASKS.map((task) => task.id));

export const REPAIR_POLL_INTERVAL = 5_000;
export const CONNECTION_POLL_INTERVAL = 3000;
export const GUARD_HEARTBEAT_FRESH_MS = 90_000;
export const GUARD_HEARTBEAT_FUTURE_SKEW_MS = 30_000;
export const CONNECT_REMOTE_GUARD_WAIT_MS = 5 * 60_000;

export const MAX_POLL_ERRORS = 5;
export const BASE_POLL_INTERVAL = 3000;
// Transient poll failures back off up to a minute instead of stopping the
// loop: the page stays resumable and a recovery on the backend is observed.
export const MAX_POLL_BACKOFF_MS = 60_000;

// A dropped SSE stream is re-armed with bounded backoff; polling keeps the
// page current while the stream is down.
export const SSE_RETRY_BASE_MS = 5_000;
export const SSE_RETRY_MAX_MS = 60_000;

// While the SSE stream delivers change notifications, polling drops to a
// slow safety net; a stream failure restores the fast interval.
export const SSE_SAFETY_POLL_INTERVAL = 15_000;

// Phase timers survive a reload of this tab: the observed times are kept per
// job in sessionStorage.
export const TASK_TIMELINE_STORAGE_PREFIX = "homelab.creation.timeline.";

// An owner reports every 15 seconds; the newest records of the job hold it.
export const OWNER_PROGRESS_LOG_WINDOW = 200;
