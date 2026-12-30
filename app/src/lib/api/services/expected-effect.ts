/** What proves that an adopted Home Assistant works, named by its owner. */
import { fetchApi } from "../client";

export interface ExpectedEffectEntity {
  entity_id: string;
  /** The name the household gave it in Home Assistant. */
  name: string;
}

export interface ExpectedEffectValue {
  kind:
    | "brightness"
    | "percentage"
    | "current_position"
    | "temperature"
    | string;
  amount: number;
}

export interface ExpectedEffectTarget {
  trigger: ExpectedEffectEntity;
  automation: ExpectedEffectEntity;
  device: ExpectedEffectEntity;
  state: string;
  value?: ExpectedEffectValue;
}

export interface ExpectedEffectState {
  service_id: string;
  status: "none" | "set";
  target?: ExpectedEffectTarget;
  confirmed_at?: string;
  /** Runs Home Assistant shows right now. */
  offers?: { target: ExpectedEffectTarget; observed_at: string }[];
  /** Why Home Assistant could not be read. */
  reason_code?: string;
}

const path = (serviceId: string) =>
  `/api/v1/services/${encodeURIComponent(serviceId)}/expected-effect`;

export async function readExpectedEffect(
  serviceId: string,
  signal?: AbortSignal,
): Promise<ExpectedEffectState> {
  const response = await fetchApi<ExpectedEffectState>(path(serviceId), {
    cache: "no-store",
    signal,
  });
  return response.data;
}

export async function confirmExpectedEffect(
  serviceId: string,
  target: ExpectedEffectTarget,
  signal?: AbortSignal,
): Promise<ExpectedEffectState> {
  const response = await fetchApi<ExpectedEffectState>(path(serviceId), {
    method: "POST",
    once: true,
    signal,
    body: JSON.stringify({
      trigger_entity_id: target.trigger.entity_id,
      automation_entity_id: target.automation.entity_id,
      device_entity_id: target.device.entity_id,
      state: target.state,
      value: target.value,
    }),
  });
  return response.data;
}

export async function removeExpectedEffect(
  serviceId: string,
  signal?: AbortSignal,
): Promise<ExpectedEffectState> {
  const response = await fetchApi<ExpectedEffectState>(path(serviceId), {
    method: "DELETE",
    once: true,
    signal,
  });
  return response.data;
}
