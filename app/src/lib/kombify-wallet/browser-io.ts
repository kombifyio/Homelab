/**
 * Hand text to the person's clipboard or disk. Used for public material only
 * (an SSH CA's public key, a signed certificate); a secret is never routed
 * through here.
 */

/** True when the text reached the clipboard. */
export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}
