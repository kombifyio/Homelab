import { ApiRequestError, fetchApi, parseApiErrorResponse } from "../client";
import { countedWrite } from "../read-share";
import { fetchWithSessionRenewal } from "#lib/auth/session-renewal.svelte.js";
import { tr } from "#lib/i18n.svelte.js";

function looksLikeHtml(body: string): boolean {
  const t = body.trimStart().toLowerCase();
  return t.startsWith("<!doctype") || t.startsWith("<html");
}

function hasDataEnvelope(payload: unknown): payload is { data: unknown } {
  return typeof payload === "object" && payload !== null && "data" in payload;
}

export function unwrapApiEnvelope<T>(payload: unknown): T {
  return hasDataEnvelope(payload) ? (payload.data as T) : (payload as T);
}

/**
 * Guard for the raw-`fetch` spec endpoints (yaml import/validate/export) which
 * may be hijacked by a reverse proxy or auth redirect returning an HTML page.
 * Throws a descriptive {@link ApiRequestError} mirroring the original inline
 * checks; otherwise returns so the caller can continue parsing.
 */
export function assertNotHtmlResponse(
  response: Response,
  body: string,
  method: string,
): void {
  const contentType = response.headers.get("content-type") || "";
  if (!looksLikeHtml(body) && !contentType.includes("text/html")) {
    return;
  }
  throw new ApiRequestError(
    [502, 503, 504].includes(response.status)
      ? tr("ui.client.runtimeUnreachable")
      : tr("ui.client.unexpectedAnswer"),
    {
      status: response.status,
      url: response.url,
      method,
      contentType,
      responseBodySnippet: body.slice(0, 2000),
    },
  );
}

/**
 * Thin wrapper over {@link fetchApi} that performs the request and returns the
 * unwrapped `data` payload. Most stack endpoints share this exact shape; the
 * helper removes the per-method `const res = await fetchApi(...)` / `return
 * res.data` boilerplate while preserving endpoint, method, body, and the
 * envelope/error semantics of {@link fetchApi}.
 */
export async function apiRequest<T>(
  method: string,
  path: string,
  body?: BodyInit,
  timeoutMs?: number,
  headers?: HeadersInit,
): Promise<T> {
  const res = await fetchApi<T>(
    path,
    body === undefined
      ? { method, timeoutMs, headers }
      : { method, body, timeoutMs, headers },
  );
  return res.data;
}

/**
 * Shared implementation for the raw-`fetch` yaml spec endpoints
 * ({@link validateKombinationImport} / {@link importKombinationSpec}). POSTs the
 * raw `content` as `application/yaml`, applies the HTML guard, unwraps the data
 * envelope, and surfaces an `invalid JSON response` error on parse failure.
 * Endpoints, headers, and error messages match the original inline code.
 */
export async function postYamlSpec<T>(
  action: string,
  path: string,
  content: string,
): Promise<T> {
  // Through the shared session renewal layer: renew once, replay once.
  const response = await fetchWithSessionRenewal(
    () =>
      countedWrite(() =>
        fetch(path, {
          method: "POST",
          credentials: "include",
          headers: {
            "Content-Type": "application/yaml",
          },
          body: content,
        }),
      ),
    {
      viaGateway: false,
      url: path,
      method: "POST",
      pendingMessage: tr("sessionRenewal.pending"),
    },
  );

  if (!response.ok) {
    throw await parseApiErrorResponse(response, { action, method: "POST" });
  }

  const text = await response.text();
  assertNotHtmlResponse(response, text, "POST");

  try {
    return unwrapApiEnvelope<T>(JSON.parse(text));
  } catch {
    throw new Error(`${action}: invalid JSON response`);
  }
}
