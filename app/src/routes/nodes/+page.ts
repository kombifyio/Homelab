import { redirect } from "@sveltejs/kit";
import type { PageLoad } from "./$types";

/**
 * Retired route. The homelab's servers are listed on the Dashboard; the old
 * address keeps working for bookmarks and links (the query is kept; browsers
 * carry the fragment across the redirect themselves).
 */
export const load: PageLoad = ({ url }) => {
  throw redirect(308, `/dashboard${url.search}`);
};
