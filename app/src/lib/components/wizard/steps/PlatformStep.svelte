<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import type { PlatformService } from "#lib/api/useCaseCatalog.js";
  import type { StackConfig } from "#lib/wizard/types.js";
  import { platformServiceWords } from "#lib/wizard/creationGoalText.js";
  import { platformOptionAvailable } from "#lib/wizard/platformServices.js";
  import { normalizeRunKitSlug } from "#lib/wizard/wizardRunRequest.js";

  let {
    config = $bindable(),
    services,
    managedAddress,
  }: {
    config: StackConfig;
    services: PlatformService[];
    managedAddress: boolean;
  } = $props();
  const kit = $derived(normalizeRunKitSlug(config));
  const offered = $derived(
    services
      .filter((service) => service.kits.includes(kit))
      .map(platformServiceWords)
      .sort((a, b) => Number(a.required) - Number(b.required)),
  );
  function select(id: string, value: string) {
    const next = { ...config.platformServices };
    if (value) next[id] = value;
    else delete next[id];
    config.platformServices = next;
  }
</script>

<section class="mx-auto max-w-3xl" aria-labelledby="platform-heading">
  <h2 id="platform-heading" class="text-2xl font-semibold tracking-tight">
    {tr("wizard.platform.title")}
  </h2>
  <p class="mt-2 text-sm text-muted-foreground">{tr("wizard.platform.hint")}</p>
  <div class="mt-6 divide-y divide-border border-y border-border">
    {#each offered as service (service.id)}
      {@const options = [service.default, ...service.alternatives]}
      {@const defaultSelected = service.enabledByDefault
        ? (platformOptionAvailable(config, service.default, managedAddress)
            ? service.default.id
            : (options.find(
                (option) =>
                  option.activation === "reach" &&
                  platformOptionAvailable(config, option, managedAddress),
              )?.id ?? ""))
        : ""}
      {@const selected = config.platformServices?.[service.id] ?? defaultSelected}
      {@const current = options.find((option) => option.id === selected)}
      <div
        class="grid items-start gap-3 py-5 sm:grid-cols-[minmax(0,1fr)_16rem] sm:gap-6"
      >
        <div>
          <label class="font-medium" for={"platform-" + service.id}
            >{service.displayName}</label
          >
          <p
            class="mt-1 text-sm text-muted-foreground"
            id={"description-" + service.id}
          >
            {(current?.note ?? service.description).replaceAll("`", "")}
          </p>
        </div>
        <select
          id={"platform-" + service.id}
          aria-describedby={"description-" + service.id}
          class="w-full rounded-lg border border-border bg-background px-3 py-2 text-sm text-foreground disabled:cursor-not-allowed disabled:opacity-60"
          disabled={service.required && options.length === 1}
          value={selected}
          onchange={(event) => select(service.id, event.currentTarget.value)}
        >
          {#if !service.required}<option value=""
              >{tr("wizard.platform.off")}</option
            >{/if}
          {#each options as option (option.id)}
            {@const available = platformOptionAvailable(
              config,
              option,
              managedAddress,
            )}
            <option value={option.id} disabled={!available}
              >{option.name}{option.realization === "recorded"
                ? " · " + tr("wizard.platform.recorded")
                : !available
                  ? " · " + tr("wizard.platform.accessRequired")
                  : ""}</option
            >
          {/each}
        </select>
      </div>
    {/each}
  </div>
</section>
