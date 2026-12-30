import type { Snippet } from "svelte";
import type { LayoutRecommendationView } from "#lib/api/layout.js";
import type { ManagedProviderID, StackConfig } from "#lib/wizard/index.js";
import type { CreationProcess } from "../core/index";
import type { HomelabServerSelection } from "../homelab-servers";

export interface CreationFrameOptions {
  process: CreationProcess;
  initialConfig?: StackConfig;
  isDeploying: boolean;
  /**
   * Keeps the entered answers and the step under this name, per owner, for
   * every frame and device (a process and its target). Without it nothing is
   * kept.
   */
  draftKey?: string;
  /** The deployment the flow adds to; with a layout flow it asks for the distribution. */
  layoutStackId?: string;
  /** The deployment the run changes, where that is not the one above. */
  homeStackId?: string;
  /** A replacement a superseded run handed back; shown to be confirmed again. */
  layoutReplacement?: LayoutRecommendationView;
  /** Changes when the shown recommendation must be asked for again. */
  layoutRefresh: number;
  /** Use cases the homelab already runs; the Goals step shows them as installed. */
  installedGoals?: readonly string[];
  /** A recommendation names a StackKit; the frame opens the step it applies to. */
  onRecommendationOpen?: () => void;
  /** A problem with the managed defaults inherited from an existing home. */
  managedSelectionIssue?: (config: StackConfig) => "offering" | "provider" | undefined;
  onmanagedproviderselect?: (provider: ManagedProviderID) => void;
  nodeOptions?: Snippet<[StackConfig]>;
  nodeAlternative?: Snippet;
  /** The person's existing servers, offered on the Server step. */
  homelab?: HomelabServerSelection;
  /** The connected server a new homelab is set up on, when it is known. */
  targetServerId?: string;
  /** The server the owner picked inside an existing deployment to place chosen use cases on. */
  preferredLayoutServerId?: string;
  /** Canonical goals already running on that deployment (must not be pinned as new placements). */
  preferredLayoutExcludedGoals?: readonly string[];
}
