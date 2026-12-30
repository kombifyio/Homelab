import { redirect } from "@sveltejs/kit";
import { browser } from "$app/env";

/**
 * Load function of every route that needs a signed-in person.
 * Checks authentication status and redirects to login if not authenticated.
 *
 * Auth state and embedded-session renewal are client-owned, so prerendered
 * requests pass through and client hydration performs the redirect.
 *
 * Sign-in comes back to the page that was asked for. Its address is read only
 * then: a guard that always read it would run again on every query change.
 */
export async function protectedLoad(event?: { url: URL }) {
  if (browser) {
    const { initAuth, isAuthenticated, sessionCheckUnconfirmed } =
      await import("#lib/stores/auth.svelte.js");
    await initAuth();
    if (!isAuthenticated()) {
      const { refreshEmbeddedCloudSession } =
        await import("#lib/auth/embedded-session.js");
      if (await refreshEmbeddedCloudSession()) {
        return {};
      }
      // No definite answer from the session check: the guard keeps the person
      // on the page instead of sending them to sign-in (AUTHENTICATION.md §6).
      if (sessionCheckUnconfirmed()) return {};
      const { resolveUnauthenticatedEntry } =
        await import("#lib/auth/unauthenticated-redirect.js");
      throw redirect(302, resolveUnauthenticatedEntry(event?.url));
    }
  }
  return {};
}
