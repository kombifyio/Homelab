import { getKitDeployment } from "#lib/api/stacks.js";
import type { LayoutRunTarget } from "#lib/api/layout.js";
import type { CreationProcess } from "../core/index";
import type { CreationFrameOptions } from "./options";

export interface RegionHost {
  readonly process: CreationProcess;
  readonly options: CreationFrameOptions;
  readonly layoutTarget: LayoutRunTarget | undefined;
}

/**
 * Whether the existing home this change goes to still has no language and time
 * zone of its own. Until that is known, or when it cannot be read, the change
 * carries none.
 */
export function followHomeWithoutRegion(
  host: RegionHost,
  set: (without: boolean) => void,
): void {
  const home = $derived(
    host.process.run === "join" || host.process.run === "extend"
      ? (host.layoutTarget?.stackId ??
          host.options.homeStackId ??
          host.options.layoutStackId)
      : undefined,
  );
  $effect(() => {
    set(false);
    if (!home) return;
    let current = true;
    getKitDeployment(home).then(
      (deployment) => {
        if (current) set(!deployment.region);
      },
      () => {},
    );
    return () => {
      current = false;
    };
  });
}
