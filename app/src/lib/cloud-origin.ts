const PUBLIC_PORTAL = "https://kombify.io";

/**
 * The Cloud origin this deployment names (`portal_url` of
 * `GET /api/v1/auth/mode`). Only `https:` is trusted, plus plain `http:` on
 * the local machine for development; anything else is the public portal.
 */
export function portalOrigin(raw: string | null = null): string {
  if (!raw) return PUBLIC_PORTAL;
  try {
    const url = new URL(raw);
    if (url.protocol === "https:") return url.origin;
    const host = url.hostname.replace(/\.$/u, "");
    if (
      url.protocol === "http:" &&
      (host === "localhost" || host === "127.0.0.1")
    ) {
      return url.origin;
    }
  } catch {
    // not a URL: the public portal
  }
  return PUBLIC_PORTAL;
}
