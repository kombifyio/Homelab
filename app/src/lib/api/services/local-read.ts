/**
 * Tokenless local read of an adopted Home Assistant
 * (`/api/v1/services/{serviceId}/local-read`).
 *
 * All four methods stay strictly ephemeral: codes and addresses are never
 * cached, logged, or persisted by this client.
 */
import { fetchApi } from "../client";
import type {
  ExpectedEffectState,
  ExpectedEffectTarget,
} from "./expected-effect";

export type LocalReadStatus = "none" | "offered" | "expired" | "connected";

export interface LocalReadState {
  service_id: string;
  status: LocalReadStatus;
  /** Home Assistant local address when connected. */
  url?: string;
  /** Confirmed target (entity IDs) when connected. */
  target?: ExpectedEffectTarget;
}

export interface LocalReadOffer {
  service_id: string;
  status: "offered";
  /** One-time public-key offer JWT; shown once and never stored client-side. */
  code: string;
  expires_at: string;
}

export interface LocalReadConnection {
  url: string;
  code: string;
}

const VALID_STATUSES: ReadonlySet<string> = new Set([
  "none",
  "offered",
  "expired",
  "connected",
]);

const path = (serviceId: string) =>
  `/api/v1/services/${encodeURIComponent(serviceId)}/local-read`;

function assertLocalReadState(
  serviceId: string,
  data: LocalReadState,
): LocalReadState {
  if (
    !data ||
    data.service_id !== serviceId ||
    !VALID_STATUSES.has(data.status)
  ) {
    throw new Error("Invalid local read status");
  }
  return data;
}

/** Read current local-read status without contacting Home Assistant. */
export async function readLocalRead(
  serviceId: string,
  signal?: AbortSignal,
): Promise<LocalReadState> {
  const response = await fetchApi<LocalReadState>(path(serviceId), {
    method: "GET",
    cache: "no-store",
    signal,
  });
  return assertLocalReadState(serviceId, response.data);
}

/** Generate a new one-time offer code for the kombify Home Assistant integration. */
export async function offerLocalRead(
  serviceId: string,
  signal?: AbortSignal,
): Promise<LocalReadOffer> {
  const response = await fetchApi<LocalReadOffer>(path(serviceId), {
    method: "POST",
    cache: "no-store",
    once: true,
    signal,
  });
  const data = response.data;
  if (
    !data ||
    data.service_id !== serviceId ||
    data.status !== "offered" ||
    typeof data.code !== "string" ||
    !data.code.trim() ||
    typeof data.expires_at !== "string" ||
    !Number.isFinite(Date.parse(data.expires_at))
  ) {
    throw new Error("Invalid local read offer");
  }
  return data;
}

/** Connect the local read using Home Assistant's address and signed answer code. */
export async function connectLocalRead(
  serviceId: string,
  connection: LocalReadConnection,
  signal?: AbortSignal,
): Promise<ExpectedEffectState> {
  const response = await fetchApi<ExpectedEffectState>(path(serviceId), {
    method: "PUT",
    cache: "no-store",
    once: true,
    signal,
    body: JSON.stringify({
      url: connection.url,
      code: connection.code,
    }),
  });
  const data = response.data;
  if (!data || data.service_id !== serviceId) {
    throw new Error("Invalid local read connection response");
  }
  return data;
}

/** End the local read on Homelab's side; allowed even after consent or adoption ends. */
export async function removeLocalRead(
  serviceId: string,
  signal?: AbortSignal,
): Promise<LocalReadState> {
  const response = await fetchApi<LocalReadState>(path(serviceId), {
    method: "DELETE",
    cache: "no-store",
    once: true,
    signal,
  });
  return assertLocalReadState(serviceId, response.data);
}
