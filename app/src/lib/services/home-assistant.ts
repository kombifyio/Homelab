import type { CanonicalService } from "../api/services";

/** Whether a canonical service represents a Home Assistant installation. */
export function isHomeAssistantService(
  service:
    | Partial<Pick<CanonicalService, "catalog" | "service_key">>
    | undefined,
): boolean {
  return (
    service?.catalog?.id === "home-assistant" ||
    service?.service_key === "home-assistant"
  );
}
