import { redirect } from "@sveltejs/kit";
import type { PageLoad } from "./$types";
import {
  MANAGED_SETUP_CONTINUATION,
  MANAGED_SETUP_CREATION_HREF,
  NEW_SERVER_CREATION_HREF,
} from "#lib/server-links.js";

/**
 * Where kombify Cloud sends a person back after a plan checkout that started
 * from the managed server (`/setup?continue_intent=homelab-managed-setup`).
 * The creation opens on a new server and its Server step chooses the managed
 * one. Only the known continuation is carried on; any other query is dropped.
 */
export const load: PageLoad = ({ url }) => {
  throw redirect(
    307,
    url.searchParams.get("continue_intent") === MANAGED_SETUP_CONTINUATION
      ? MANAGED_SETUP_CREATION_HREF
      : NEW_SERVER_CREATION_HREF,
  );
};
