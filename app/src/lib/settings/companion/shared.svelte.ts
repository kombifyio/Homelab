/**
 * The one Companion settings controller of this document, over the Windows
 * client's bridge. The Companion tab and the Companion control in the rail
 * head hold it together (`retain()`), so they read and watch once and show one
 * value: the desktop Companion's own `enabled`, which Homelab never copies.
 *
 * The read is wrapped only to keep why the last one failed: `unavailable`
 * (this installation cannot show the Companion) is not a fault, any other
 * failure is. The controller keeps its last snapshot after a failed read, so
 * this is the only sign that the snapshot may be out of date; an answered
 * watch or read clears it.
 */
import {
  CompanionBridgeError,
  createCompanionAdapter,
} from "#lib/client/companion-bridge.js";
import {
  createCompanionSettingsController,
  type CompanionSettingsController,
} from "./controller.js";

const failure = $state<{ read: "unavailable" | "failed" | null }>({
  read: null,
});
let shared: CompanionSettingsController | null = null;

export function companionSettingsController(): CompanionSettingsController {
  if (shared) return shared;
  const adapter = createCompanionAdapter();
  shared = createCompanionSettingsController({
    ...adapter,
    async read() {
      try {
        const snapshot = await adapter.read();
        failure.read = null;
        return snapshot;
      } catch (error) {
        failure.read =
          error instanceof CompanionBridgeError && error.code === "unavailable"
            ? "unavailable"
            : "failed";
        throw error;
      }
    },
    // A watch the program answered with the same revision is followed by no
    // read, so it is what clears a failure an earlier read left.
    async watch(after, signal) {
      const revision = await adapter.watch(after, signal);
      failure.read = null;
      return revision;
    },
  });
  return shared;
}

/** Why the last read failed, `null` after a read that answered. */
export const companionSettingsReadFailure = {
  get current() {
    return failure.read;
  },
};
