import { authStore } from "#lib/stores/auth.svelte.js";

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
// An identity-provider subject such as `auth0|…` or `google-oauth2|…`.
const PROVIDER_SUBJECT = /^[\w.-]+\|\S+$/;
// A provider's numeric account id (Google, GitHub and others).
const NUMERIC_SUBJECT = /^\d{8,}$/;

function isSubjectToken(token: string): boolean {
  return (
    token.includes("@") ||
    UUID.test(token) ||
    PROVIDER_SUBJECT.test(token) ||
    NUMERIC_SUBJECT.test(token)
  );
}

/**
 * A name fit to show a person: trimmed with single spaces, and null when any
 * part of it is the email or a subject id a sign-in without a name carries in
 * its place ("auth0|abc John", "User 1b4e…").
 */
export function shownName(raw: string | null | undefined): string | null {
  const name = raw?.trim().replace(/\s+/gu, " ");
  if (!name) return null;
  return name.split(" ").some(isSubjectToken) ? null : name;
}

/** The signed-in person's own name; null when the sign-in carries none. */
export function personName(): string | null {
  return shownName(authStore.cloudUser?.name);
}

/** The signed-in person's first name; null when the sign-in carries none. */
export function personFirstName(): string | null {
  return (
    shownName(authStore.cloudUser?.given_name) ??
    personName()?.split(" ")[0] ??
    null
  );
}
