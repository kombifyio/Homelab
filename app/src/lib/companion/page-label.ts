/**
 * The name of a page in the person's language, for the line in the Companion
 * panel that says which page it reads. The title in the context itself stays
 * English (`titleForRoute`): the agent reads that one.
 */
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

const PAGE_NAMES: ReadonlyArray<readonly [RegExp, MessageKey]> = [
  [/^\/(?:dashboard)?$/, "nav.dashboard"],
  [/^\/stacks\/new$/, "wizard.title"],
  [
    /^\/stacks\/creating$/,
    "ui.stacksCreating.creatingStackkitDeploymentKombifyHomelab",
  ],
  [/^\/servers\/connect$/, "connect.title"],
  [
    /^\/stacks\/[^/]+\/servers\/new$/,
    "ui.stacksIdServersNew.addNodeKombifyHomelab",
  ],
  [
    /^\/stacks\/[^/]+\/servers\/[^/]+$/,
    "ui.stacksIdServersServerId.serverDetailsKombifyHomelab",
  ],
  [/^\/(?:stacks\/[^/]+\/)?use-cases\/new$/, "nav.addUseCases"],
  [/^\/stacks(?:\/[^/]+)?$/, "nav.group.homelab"],
  [/^\/services(?:\/|$)/, "nav.services"],
  [/^\/monitoring(?:\/|$)/, "nav.monitoring"],
  [/^\/actors$/, "nav.actors"],
  [/^\/settings(?:\/|$)/, "nav.settings"],
  [/^\/notifications$/, "nav.notifications"],
];

/** Undefined for a page without a name of its own; the panel then shows the title. */
export function pageLabel(route: string): string | undefined {
  const path = route.length > 1 ? route.replace(/\/+$/, "") : route;
  const key = PAGE_NAMES.find(([pattern]) => pattern.test(path))?.[1];
  // A window title carries the product after the page's own name.
  return key && tr(key).split(" | ")[0];
}
