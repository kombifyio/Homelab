import { MediaQuery } from "svelte/reactivity";
import { fromStore } from "svelte/store";
import type { NavItem } from "#lib/navigation.js";
import { railSections } from "#lib/rail/places.js";
import { accountNavigation } from "#lib/stores/accountNavigation.svelte.js";
import { features } from "#lib/stores/features.js";
import { onViewContextRequest } from "#lib/stores/postMessageBridge.js";
import {
  sendToPortal,
  TOOL_ID,
} from "#lib/stores/post-message-bridge/transport.js";
import { CREATION_EMBED_PATH } from "#lib/creation/core/embed-contract.js";

/**
 * The rail's entries as tabs, in the person's order and without what they hid.
 * Cloud owns account navigation around the embed; the tool's own settings and
 * adding use cases stay reachable here. Own links stay in the rails: a tab
 * would open them inside this frame. Both forms of the embed use the width of
 * the actual Homelab frame.
 */
export function embeddedSections() {
  const phone = new MediaQuery("max-width: 47.99rem");
  const flags = fromStore(features);
  const items = $derived.by(() => {
    void flags.current;
    return railSections(
      accountNavigation.current.navigation,
      features.isEnabled,
      phone.current,
    )
      .flatMap((section) => section.items)
      .flatMap((item) => (item.entry ? [{ ...item, entry: item.entry }] : []));
  });
  return () => items;
}

function sectionId(items: readonly NavItem[], pathname: string) {
  // A server detail belongs to its row on the Dashboard. No server, app,
  // query, label or other part of the URL is ever sent to the host here.
  const path = /^\/stacks\/[^/]+\/servers\/[^/]+\/?$/.test(pathname)
    ? "/dashboard"
    : pathname;
  return (
    items.find(({ href }) => path === href || path.startsWith(href + "/"))
      ?.id ?? null
  );
}

/** Host-owned chrome has no second row in the frame. The portal resolves
 * these section ids to its own allowed links and translated labels. */
export function reportEmbeddedSections(hostedPath: () => string | null) {
  const sections = embeddedSections();
  const header = {
    type: "homelab-navigation",
    schema: "homelab.navigation/v1",
    tool: TOOL_ID,
  };
  let reporting = false;
  $effect(() => {
    const path = hostedPath();
    if (!path || path === CREATION_EMBED_PATH) {
      if (reporting) sendToPortal({ ...header, cleared: true });
      reporting = false;
      return;
    }
    reporting = true;
    const items = sections().map(({ entry }) => entry);
    const active = sectionId(items, path);
    const publish = () =>
      sendToPortal({
        ...header,
        sections: items.map(({ id }) => id),
        active,
      });
    publish();
    // A portal attaching after the first render asks for the current view.
    return onViewContextRequest(publish);
  });
}
