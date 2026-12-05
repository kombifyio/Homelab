/**
 * Which errors SvelteKit hands to `handleError` are worth a Sentry event: the
 * same rule `@sentry/sveltekit`'s `handleErrorWithSentry` applies (an expected
 * 4xx or a validation failure is not an incident), kept here so the hook can
 * decide before the SDK is loaded.
 */
export interface ClientErrorInput {
  error: unknown;
  status?: number;
  kind?: string;
}

function errorStatus(error: unknown): number | undefined {
  if (error == null || typeof error !== "object") return undefined;
  try {
    const { status } = error as { status?: unknown };
    return typeof status === "number" ? status : undefined;
  } catch {
    return undefined;
  }
}

export function shouldCaptureClientError(input: ClientErrorInput): boolean {
  if (input.kind) {
    if (input.kind === "validation") return false;
    if (input.kind === "unknown") return true;
    const status = errorStatus(input.error);
    return status === undefined || status >= 500;
  }
  const status = input.status;
  if (status && status >= 400 && status < 500) return false;
  const fromError = errorStatus(input.error);
  return !(fromError !== undefined && fromError >= 400 && fromError < 500);
}
