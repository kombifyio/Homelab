import { pushState } from "$app/navigation";
import { page } from "$app/state";
import type { CanonicalService } from "#lib/api/services.js";
import type { NodeView } from "#lib/dashboard/homelab-model.js";
import type { ServiceDetailTab } from "@kombiverselabs/ui/service";
import { onMount } from "svelte";
import { filterDetailMembers } from "./operations.js";

/**
 * Service detail sheet, deep-linked as `?service=<id>` like the Services
 * page: a click pushes the address, back closes it.
 */
export class DashboardServiceSheet {
  serviceId = $state<string | null>(null);
  tab = $state<ServiceDetailTab>("overview");

  private readonly getServices: () => readonly CanonicalService[];
  private readonly getNodeViews: () => readonly NodeView[];

  readonly service = $derived.by(() =>
    this.serviceId
      ? (this.getServices().find((service) => service.id === this.serviceId) ??
        null)
      : null,
  );

  readonly nodeName = $derived.by(() =>
    this.service
      ? this.getNodeViews().find(
          (node) =>
            node.apps.includes(this.service!) ||
            node.system.includes(this.service!),
        )?.name
      : undefined,
  );

  readonly members = $derived.by(() =>
    filterDetailMembers(this.service, this.getServices()),
  );

  constructor(options: {
    getServices: () => readonly CanonicalService[];
    getNodeViews: () => readonly NodeView[];
  }) {
    this.getServices = options.getServices;
    this.getNodeViews = options.getNodeViews;

    onMount(() => {
      this.syncFromLocation();
      window.addEventListener("popstate", this.syncFromLocation);
      return () => {
        window.removeEventListener("popstate", this.syncFromLocation);
      };
    });
  }

  open = (serviceId: string) => {
    this.tab = "overview";
    this.serviceId = serviceId;
    const url = new URL(page.url.href);
    url.searchParams.set("service", serviceId);
    void pushState(url, {});
  };

  close = () => {
    if (!this.serviceId) return;
    this.serviceId = null;
    const url = new URL(page.url.href);
    url.searchParams.delete("service");
    void pushState(url, {});
  };

  private syncFromLocation = () => {
    this.serviceId = new URL(window.location.href).searchParams.get("service");
  };
}
