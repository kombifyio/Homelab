/**
 * The read side of the account's AI use choice, without the AI SDK.
 *
 * `refreshAiSetup` (every signed-in session) and the AI provider settings read
 * the account's choice with one `GET`; neither needs the SDK's record parser.
 * Keeping this module free of `@kombiverselabs/ai-sdk` keeps that whole package
 * (schemas, validators, the agent catalogue) out of the app shell, the Settings
 * route and the background read. The notice (`ai-use.ts`) is the only reader of
 * the SDK and shares the Gateway helpers below.
 */

export type AiUseChoice = "undecided" | "kombify" | "own" | "none";

/**
 * The account document path of `@kombiverselabs/ai-sdk`
 * (`AI_USE_ACCOUNT_DOCUMENT_PATH`). Typed against the SDK's literal, so a path
 * the SDK changes fails the type check here instead of drifting silently.
 */
export const AI_USE_ACCOUNT_DOCUMENT_PATH: (typeof import("@kombiverselabs/ai-sdk"))["AI_USE_ACCOUNT_DOCUMENT_PATH"] =
  "/v1/ai/settings/account-design";

const GATEWAY_API_BASE =
  (import.meta.env.VITE_GATEWAY_API_BASE as string | undefined)?.replace(
    /\/+$/,
    "",
  ) || "";

/** The Gateway origin, or null when this Homelab has no Gateway (self-hosted). */
export function gatewayOrigin(): string | null {
  if (!GATEWAY_API_BASE || typeof window === "undefined") return null;
  try {
    return new URL(GATEWAY_API_BASE).origin;
  } catch {
    return null;
  }
}

export async function gatewayToken(): Promise<string | null> {
  try {
    const { getGatewayToken } = await import("#lib/auth/gateway-auth.js");
    return (await getGatewayToken()) || null;
  } catch {
    return null;
  }
}

export async function fetchAiUse(): Promise<AiUseChoice | null> {
  const origin = gatewayOrigin();
  if (!origin) return null;
  const token = await gatewayToken();
  if (!token) return null;
  try {
    const response = await fetch(`${origin}${AI_USE_ACCOUNT_DOCUMENT_PATH}`, {
      headers: { accept: "application/json", authorization: `Bearer ${token}` },
    });
    if (!response.ok) return null;
    const choice = (
      (await response.json()) as { aiUse?: { choice?: unknown } } | null
    )?.aiUse?.choice;
    return choice === "kombify" || choice === "own" || choice === "none"
      ? choice
      : "undecided";
  } catch {
    return null;
  }
}
