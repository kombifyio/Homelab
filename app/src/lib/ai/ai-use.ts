/**
 * The account's AI use choice (`aiUse` of AI Platform's account document
 * `GET /v1/ai/settings/account-design`, D-2026-11-10-05): the one record every
 * kombify app reads and none copies (workspace
 * `platform/standards/local-ai-runtimes.v1.md` rule 7). kombify Cloud owns
 * the control; Homelab Runtime shows it and, in the first-run setup, records
 * the acknowledged AI notice (below).
 *
 * `null`: no Gateway configured (self-hosted), signed out, or the record could
 * not be read. A failed read never disables anything.
 */
import {
  AI_USE_NOTICE_VERSION,
  aiUseNoticeCurrent,
  parseAiUseRecord,
  type AiUseRecord,
} from "@kombiverselabs/ai-sdk";
import {
  AI_USE_ACCOUNT_DOCUMENT_PATH,
  gatewayOrigin,
  gatewayToken,
} from "#lib/ai/ai-use-account.js";

export type { AiUseRecord };

// -- the AI notice, as the first-run setup shows it ---------------------------
//
// Read and written exactly as Companion Studio does
// (kombify-AI-Platform `services/companion-studio/apps/workbench/src/lib/aiUse/
// aiUseStore.ts`): the account document `GET|PUT /v1/ai/settings/account-design`
// with its revision as `If-Match` and one re-read after a lost race (412), or,
// while the AI module flag `menu_known_before_workbench` is on, the person-level
// record `PUT /v1/account/consent` (D-2026-11-18-13), falling back to the
// document when the Gateway does not serve it yet (404). The notice version and
// the rule for "current" are the shared ones of `@kombiverselabs/ai-sdk`.

/** The AI module flag that moves the notice answer to the account consent record. */
const MENU_READINESS_FLAG = "menu_known_before_workbench";

class AiUseRequestError extends Error {
  constructor(readonly status: number) {
    super(`ai_use_request_${status}`);
  }
}

async function gatewayJson<T>(
  path: string,
  init: {
    method?: string;
    headers?: Record<string, string>;
    body?: string;
  } = {},
): Promise<T> {
  const origin = gatewayOrigin();
  const token = origin ? await gatewayToken() : null;
  if (!origin || !token) throw new AiUseRequestError(401);
  const response = await fetch(`${origin}${path}`, {
    method: init.method ?? "GET",
    body: init.body,
    cache: "no-store",
    headers: {
      Accept: "application/json",
      Authorization: `Bearer ${token}`,
      ...init.headers,
    },
  });
  if (!response.ok) throw new AiUseRequestError(response.status);
  return (await response.json().catch(() => ({}))) as T;
}

async function readAccountDocument(): Promise<{
  record: AiUseRecord;
  revision: number;
}> {
  const document = await gatewayJson<{ revision?: unknown; aiUse?: unknown }>(
    AI_USE_ACCOUNT_DOCUMENT_PATH,
  );
  return {
    record: parseAiUseRecord(document.aiUse),
    revision:
      typeof document.revision === "number" &&
      Number.isSafeInteger(document.revision)
        ? document.revision
        : 0,
  };
}

/**
 * The account's AI use record, or null when it is unknown: no Gateway, signed
 * out, or the read failed. Per the read failure rule an unknown record asks
 * nobody and blocks nothing.
 */
export async function readAiUseRecord(): Promise<AiUseRecord | null> {
  if (!gatewayOrigin()) return null;
  try {
    return (await readAccountDocument()).record;
  } catch {
    return null;
  }
}

/** True when the notice must be shown: the record is known and its notice is not current. */
export function aiNoticeDue(record: AiUseRecord | null): boolean {
  return record !== null && !aiUseNoticeCurrent(record);
}

async function menuReadinessFlag(): Promise<boolean> {
  const query = new URLSearchParams({ tool: "ai" });
  query.append("keys", MENU_READINESS_FLAG);
  try {
    const payload = await gatewayJson<{ flags?: Record<string, unknown> }>(
      `/v1/entitlements/flags?${query.toString()}`,
    );
    return payload.flags?.[MENU_READINESS_FLAG] === true;
  } catch {
    return false;
  }
}

/**
 * Records the acknowledged notice. No AI question is asked: the account keeps
 * a stored "own or local AI", everything else becomes kombify Cloud AI, the
 * standard. Throws when the record cannot be written, so the caller keeps the
 * person on the notice and says so.
 */
export async function acknowledgeAiNotice(
  record: AiUseRecord | null,
): Promise<AiUseRecord> {
  const choice: "kombify" | "own" =
    record?.choice === "own" ? "own" : "kombify";
  if (await menuReadinessFlag()) {
    try {
      await gatewayJson<unknown>("/v1/account/consent", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          notice: { version: AI_USE_NOTICE_VERSION, choice },
        }),
      });
      return (await readAccountDocument()).record;
    } catch (error) {
      if (!(error instanceof AiUseRequestError) || error.status !== 404)
        throw error;
    }
  }
  const change = { choice, noticeVersion: AI_USE_NOTICE_VERSION };
  const put = (revision: number) =>
    gatewayJson<{ aiUse?: unknown }>(AI_USE_ACCOUNT_DOCUMENT_PATH, {
      method: "PUT",
      headers: {
        "Content-Type": "application/json",
        "If-Match": `"${revision}"`,
      },
      body: JSON.stringify({ aiUse: change }),
    });
  let saved: { aiUse?: unknown };
  try {
    saved = await put((await readAccountDocument()).revision);
  } catch (error) {
    if (!(error instanceof AiUseRequestError) || error.status !== 412)
      throw error;
    saved = await put((await readAccountDocument()).revision);
  }
  return saved.aiUse !== undefined
    ? parseAiUseRecord(saved.aiUse)
    : (await readAccountDocument()).record;
}
