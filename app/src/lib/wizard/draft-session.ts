/**
 * Creation drafts belong to the account that is signed in. A sign-out need not
 * reload the page, so whatever still waits to be written then is dropped here:
 * it would otherwise reach Homelab under the next account.
 */
let current = new AbortController();

/** Aborted once the sign-in it was read under has ended. */
export function draftSession(): AbortSignal {
  return current.signal;
}

export function endDraftSession(): void {
  current.abort();
  current = new AbortController();
}
