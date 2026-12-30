// How the update of the software or of an app ended, per `?update=` state.

export const RELEASE_UPDATES: Record<string, string | undefined> = {
  returned: "returned",
  "returned-data": "returned_with_data",
  unfinished: "unfinished",
  unconfirmed: undefined,
  unchanged: "unchanged",
};
// An update Homelab started whose job ended without a recorded outcome.
export const RELEASE_JOBS: Record<string, string> = {
  "job-lost": "stackkits_upgrade_unfinished",
  "job-refused": "stackkits_upgrade_service_stopped",
};
export const APP_UPDATES: Record<string, Record<string, string>> = {
  "app-busy": { result: "refused", reason_code: "server_busy" },
  "app-not-reached": {
    result: "refused",
    reason_code: "update_not_dispatched",
  },
  "app-not-started": {
    result: "refused",
    reason_code: "checkpoint_failed",
    operation_state: "abandoned",
  },
  "app-returned": {
    result: "rolled_back",
    reason_code: "verify_failed",
    operation_state: "finalized",
  },
  "app-returned-only": { result: "rolled_back", reason_code: "verify_failed" },
};
