/**
 * Which managed providers the wizard shows for the selected size, and which one
 * it starts at. A provider without free capacity is not shown; the first
 * provider of the offering's order with free capacity is the default. A choice
 * the person made stays until that provider cannot take a server any more.
 */
import type { ManagedServerLocation, MonthlyRuntimeOffering } from "#lib/api/stacks.js";
import type { ServerFit } from "#lib/api/unifier.js";
import type { ManagedProviderID, StackConfig } from "#lib/wizard/index.js";
import { buildsAt } from "#lib/wizard/managed-locations.js";
import { managedProviderLabel, type managedProviders } from "#lib/wizard/managed-providers.js";
import { untrack } from "svelte";
import {
  isManagedCreationHeld,
  isManagedLocationOpen,
  managedCreationPauses,
  managedCreationScope,
  managedLocationScopes,
  type ManagedCreationScope,
} from "./creation-pause.svelte.js";

type Provider = (typeof managedProviders)[number];

interface ManagedProviderChoiceOptions {
  config: () => StackConfig;
  providers: () => readonly Provider[];
  offering: () => MonthlyRuntimeOffering | undefined;
  serverFit: () => ServerFit | undefined;
  /** Selects a provider without counting it as the person's choice. */
  select: (provider: ManagedProviderID) => void;
}

/** Watches scopes and tells once each of them answered. */
function watchScopes(scopes: readonly ManagedCreationScope[], read: () => void): () => void {
  const stop = scopes.map((scope) => managedCreationPauses.watch(scope));
  let active = true;
  void Promise.all(scopes.map((scope) => managedCreationPauses.refresh(scope))).then(() => {
    if (active) read();
  });
  return () => {
    active = false;
    for (const end of stop) end();
  };
}

export class ManagedProviderChoice {
  /** The person's provider that had to be replaced, by its name. */
  replaced = $state("");
  #options: ManagedProviderChoiceOptions;
  #readScopes = $state.raw("");
  #readLocations = $state.raw("");
  // An IONOS Standard server can need the larger execution size. The last IONOS
  // fit keeps that requirement while another provider is selected.
  #ionosFit = $state.raw<ServerFit>();

  constructor(options: ManagedProviderChoiceOptions) {
    this.#options = options;
    $effect(() => {
      const fit = options.serverFit();
      if (fit?.provider_id === "ionos") this.#ionosFit = fit;
    });
    // The keys change only when the scopes do; the arrays are new on every edit.
    $effect(() => {
      const key = this.#scopeKey;
      return untrack(() => watchScopes(this.#scopes, () => (this.#readScopes = key)));
    });
    $effect(() => {
      const key = this.#locationKey;
      return untrack(() => watchScopes(this.#locationScopes, () => (this.#readLocations = key)));
    });
    // A kept draft or an account limited to the EU can carry a place this
    // account is not offered, or its former providers; the offering decides.
    $effect(() => {
      const offered = options.offering()?.locations;
      const config = options.config();
      const kept = config.managedLocation;
      if (!offered || !kept) return;
      const current = offered.find((item) =>
        Object.entries(kept.provider_regions).some(
          ([provider, region]) => item.provider_regions[provider] === region,
        ),
      );
      if (current && !current.default && JSON.stringify(current) === JSON.stringify(kept)) return;
      untrack(() => (config.managedLocation = current?.default ? undefined : current));
    });
    let size = options.config().runtimeOfferingId;
    $effect(() => {
      const config = options.config();
      const current = config.providerId;
      const sizeChanged = config.runtimeOfferingId !== size;
      size = config.runtimeOfferingId;
      if (!this.#candidates.length) return;
      const first = this.#ranked[0];
      if (!first || (!this.checked && !(sizeChanged && !config.providerChosen))) return;
      const kept = config.providerChosen && this.#ranked.some((item) => item.value === current);
      if (kept || first.value === current) return;
      untrack(() => {
        this.replaced = config.providerChosen ? managedProviderLabel(current) : "";
        options.select(first.value);
      });
    });
  }

  /** Whether every provider answered for this size, so the list no longer changes by itself. */
  get checked(): boolean {
    return this.#candidates.length > 0 && this.#readScopes === this.#scopeKey;
  }

  /** Whether every provider answered and none of them can take a server of this size. */
  get noneFree(): boolean {
    return this.checked && this.#ranked.length === 0;
  }

  /** The providers to show: those that can take a server, or every provider until they answered. */
  get shown(): readonly Provider[] {
    if (this.checked) return this.#ranked;
    return this.#candidates.length ? this.#candidates : this.#options.providers();
  }

  /** Reads every provider and place of this size again. */
  async refresh(): Promise<void> {
    await Promise.all(
      [...this.#scopes, ...this.#locationScopes].map((scope) => managedCreationPauses.refresh(scope)),
    );
  }

  /** Providers that sell this size, in the offering's default order. */
  #candidates = $derived.by(() => {
    const offering = this.#options.offering();
    if (!offering) return [];
    const order = offering.provider_order ?? [];
    const rank = (value: string) => (order.includes(value) ? order.indexOf(value) : order.length);
    return this.#options
      .providers()
      .filter((item) => offering.provider_packages?.[item.value])
      .filter((item) => buildsAt(this.#options.config().managedLocation, item.value))
      .toSorted((left, right) => rank(left.value) - rank(right.value));
  });

  #scopes = $derived(
    this.#candidates
      .map((item) => managedCreationScope(this.#options.config(), this.#ionosFit, item.value))
      .filter((scope): scope is ManagedCreationScope => scope !== null),
  );

  /** Every place the size is offered in, default first; a single one is no choice. */
  get locations(): readonly ManagedServerLocation[] {
    const all = this.#options.offering()?.locations ?? [];
    return all.length > 1 ? all : [];
  }

  /** The place of the next server: the chosen one, else the default. */
  get location(): ManagedServerLocation | undefined {
    return this.#options.config().managedLocation ?? this.locations.find((item) => item.default);
  }

  /**
   * Whether a server can be ordered at this place. The default place is always
   * open and says itself when it is full; any other opens only while at least
   * two providers there confirm a free server.
   */
  locationState(location: ManagedServerLocation): "open" | "checking" | "closed" {
    if (isManagedLocationOpen(this.#options.config(), location)) return "open";
    return this.#readLocations === this.#locationKey ? "closed" : "checking";
  }

  /** The person's place. A provider that does not build there gives way to one that does. */
  chooseLocation(location: ManagedServerLocation): void {
    const config = this.#options.config();
    config.managedLocation = location.default ? undefined : location;
    this.replaced = "";
    if (buildsAt(location, config.providerId)) return;
    config.providerChosen = false;
    const first = this.#providersAt(location)[0];
    if (first) this.#options.select(first.value);
  }

  #providersAt(location: ManagedServerLocation): Provider[] {
    const offering = this.#options.offering();
    return this.#options
      .providers()
      .filter((item) => offering?.provider_packages?.[item.value] && buildsAt(location, item.value));
  }

  #locationScopes = $derived(
    this.locations
      .filter((item) => !item.default)
      .flatMap((location) => managedLocationScopes(this.#options.config(), location)),
  );

  #locationKey = $derived(JSON.stringify(this.#locationScopes));

  #scopeKey = $derived(JSON.stringify(this.#scopes));

  /** Candidates that are not held; a confirmed free provider comes before an unanswered one. */
  #ranked = $derived.by(() => {
    const free = this.#candidates.filter((item) => !isManagedCreationHeld(this.#pause(item.value)));
    return [...free.filter((item) => this.#available(item)), ...free.filter((item) => !this.#available(item))];
  });

  #pause(provider: ManagedProviderID) {
    return managedCreationPauses.get(
      managedCreationScope(this.#options.config(), this.#ionosFit, provider),
    );
  }

  #available(provider: Provider): boolean {
    return this.#pause(provider.value)?.provider_availability?.state === "available";
  }
}
