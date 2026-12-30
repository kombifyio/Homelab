<script lang="ts">
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import type {
    AdoptionDraft,
    AdoptionDraftDecision,
    AdoptionDraftItem,
    AdoptionDraftValue,
  } from "#lib/api/services.js";

  let {
    draft,
    choices,
    disabled = false,
    onChoose,
  }: {
    draft: AdoptionDraft;
    choices: Record<string, string>;
    disabled?: boolean;
    onChoose: (id: string, choice: string) => void;
  } = $props();

  // An id without a text here is left out; the API carries more than people read.
  const VALUES: Record<string, MessageKey> = {
    installation_type: "ui.services.adoptionDraft.value.installation_type",
    container: "ui.services.adoptionDraft.value.container",
    version: "ui.services.adoptionDraft.value.version",
    data_path: "ui.services.adoptionDraft.value.data_path",
    installation_identity:
      "ui.services.adoptionDraft.value.installation_identity",
    network: "ui.services.adoptionDraft.value.network",
    devices: "ui.services.adoptionDraft.value.devices",
    custom_components: "ui.services.adoptionDraft.value.custom_components",
    external_recorder: "ui.services.adoptionDraft.value.external_recorder",
    broker: "ui.services.adoptionDraft.value.broker",
    integrations: "ui.services.adoptionDraft.value.integrations",
    automations: "ui.services.adoptionDraft.value.automations",
    addons: "ui.services.adoptionDraft.value.addons",
    community_packages: "ui.services.adoptionDraft.value.community_packages",
    storage: "ui.services.adoptionDraft.value.storage",
    external_services: "ui.services.adoptionDraft.value.external_services",
    supported_settings: "ui.services.adoptionDraft.value.supported_settings",
  };
  const TYPES: Record<string, MessageKey> = {
    container: "ui.services.adoptionDraft.type.container",
    haos: "ui.services.adoptionDraft.type.haos",
    supervised: "ui.services.adoptionDraft.type.supervised",
  };
  const BROKERS: Record<string, MessageKey> = {
    none: "ui.services.adoptionDraft.none",
    same_host: "ui.services.adoptionDraft.broker.same_host",
    other_host: "ui.services.adoptionDraft.broker.other_host",
    several: "ui.services.adoptionDraft.broker.several",
  };
  const REASONS: Record<string, MessageKey> = {
    not_proven: "ui.services.adoptionDraft.reason.not_proven",
    not_reported: "ui.services.adoptionDraft.reason.not_reported",
    not_readable: "ui.services.adoptionDraft.reason.not_readable",
    not_conclusive: "ui.services.adoptionDraft.reason.not_conclusive",
    addons_not_read: "ui.services.adoptionDraft.reason.addons_not_read",
    manual_not_listed: "ui.services.adoptionDraft.reason.manual_not_listed",
    version_differs: "ui.services.adoptionDraft.reason.version_differs",
    basic_settings_only: "ui.services.adoptionDraft.reason.basic_settings_only",
  };
  const ORIGINS: Record<string, MessageKey> = {
    official: "ui.services.adoptionDraft.item.origin.official",
    community: "ui.services.adoptionDraft.item.origin.community",
    hacs: "ui.services.adoptionDraft.item.origin.hacs",
    manual: "ui.services.adoptionDraft.item.origin.manual",
  };
  const LOCATIONS: Record<string, MessageKey> = {
    installation: "ui.services.adoptionDraft.item.location.installation",
    supervisor: "ui.services.adoptionDraft.item.location.supervisor",
    same_host: "ui.services.adoptionDraft.broker.same_host",
    other_host: "ui.services.adoptionDraft.broker.other_host",
    internet: "ui.services.adoptionDraft.item.location.internet",
  };
  const SOURCES: Record<string, MessageKey> = {
    guard_inventory: "ui.services.adoptionDraft.source.guard_inventory",
    installation: "ui.services.adoptionDraft.source.installation",
    lifecycle_contract: "ui.services.adoptionDraft.source.lifecycle_contract",
  };
  const VALIDITY: Record<string, MessageKey> = {
    until_source_changes:
      "ui.services.adoptionDraft.validity.until_source_changes",
    until_next_report: "ui.services.adoptionDraft.validity.until_next_report",
    expired: "ui.services.adoptionDraft.validity.expired",
    unknown: "ui.services.adoptionDraft.validity.unknown",
  };
  const SETTING_TYPES: Record<string, MessageKey> = {
    text: "ui.services.adoptionDraft.item.setting.text",
    integer: "ui.services.adoptionDraft.item.setting.integer",
    number: "ui.services.adoptionDraft.item.setting.number",
    boolean: "ui.services.adoptionDraft.item.setting.boolean",
    list: "ui.services.adoptionDraft.item.setting.list",
    group: "ui.services.adoptionDraft.item.setting.group",
  };
  const NETWORK: Record<string, MessageKey> = {
    backup: "ui.services.adoptionDraft.item.network.backup",
    media: "ui.services.adoptionDraft.item.network.media",
    share: "ui.services.adoptionDraft.item.network.share",
  };
  const DISK: Record<string, MessageKey> = {
    backup: "ui.services.adoptionDraft.item.disk.backup",
    media: "ui.services.adoptionDraft.item.disk.media",
    share: "ui.services.adoptionDraft.item.disk.share",
  };
  // Product and protocol names, the same in every language.
  const TECHNICAL: Record<string, string> = {
    sqlite: "SQLite",
    mysql: "MySQL",
    mariadb: "MariaDB",
    postgresql: "PostgreSQL",
    mssql: "Microsoft SQL Server",
    cifs: "SMB",
    nfs: "NFS",
  };
  const DECISIONS: Record<string, MessageKey> = {
    other_installations:
      "ui.services.adoptionDraft.decision.other_installations",
    installation_identity:
      "ui.services.adoptionDraft.decision.installation_identity",
    version: "ui.services.adoptionDraft.decision.version",
    image: "ui.services.adoptionDraft.decision.image",
    custom_components: "ui.services.adoptionDraft.decision.custom_components",
    external_recorder: "ui.services.adoptionDraft.decision.external_recorder",
    broker: "ui.services.adoptionDraft.decision.broker",
    external_services: "ui.services.adoptionDraft.decision.external_services",
    contents: "ui.services.adoptionDraft.decision.contents",
  };
  const CHOICES: Record<string, MessageKey> = {
    use_exact_container: "ui.services.adoptionDraft.choice.use_exact_container",
    use_installation_version:
      "ui.services.adoptionDraft.choice.use_installation_version",
    keep_unchanged: "ui.services.adoptionDraft.choice.keep_unchanged",
    leave_unmanaged: "ui.services.adoptionDraft.choice.leave_unmanaged",
  };

  const analyzed = $derived(draft.consents.read_configuration === "given");
  // Before the configuration is read, one sentence below says so for all of it.
  const rows = $derived(
    draft.values.flatMap((row) => {
      const label = VALUES[row.id];
      const unread =
        !analyzed && row.source === "installation" && row.status === "unknown";
      return label && !unread ? [{ row, label }] : [];
    }),
  );
  const declined = $derived(
    draft.decisions.some((point) => choices[point.id] === "leave_unmanaged"),
  );
  const open = $derived(draft.decisions.some((point) => !choices[point.id]));

  // A container ID is known by its first twelve characters.
  const short = (value: string) =>
    /^[0-9a-f]{64}$/.test(value) ? value.slice(0, 12) : value;

  function valueText(row: AdoptionDraftValue): string {
    if (row.status === "unknown")
      return tr("ui.services.adoptionDraft.unknown");
    if (typeof row.value === "boolean")
      return row.value
        ? tr("ui.services.adoptionDraft.yes")
        : tr("ui.services.adoptionDraft.none");
    if (Array.isArray(row.value))
      return row.value.length > 0
        ? row.value.join(", ")
        : tr("ui.services.adoptionDraft.none");
    if (typeof row.value === "number")
      return row.value > 0
        ? String(row.value)
        : tr("ui.services.adoptionDraft.none");
    const text = row.value ?? "";
    const named =
      row.id === "installation_type"
        ? TYPES[text]
        : row.id === "broker"
          ? BROKERS[text]
          : undefined;
    return named ? tr(named) : short(text);
  }

  function itemName(item: AdoptionDraftItem): string {
    if (item.kind === "database")
      return tr("ui.services.adoptionDraft.item.database");
    if (item.kind === "network_storage") {
      const [use = "", type] = (item.detail ?? "").split("/");
      return tr(
        (type === "disk" ? DISK : NETWORK)[use] ??
          "ui.services.adoptionDraft.item.network.unknown",
      );
    }
    if (item.origin === "local")
      return tr("ui.services.adoptionDraft.item.localAddon");
    return item.name || item.id || tr("ui.services.adoptionDraft.unknown");
  }

  function allowedText(item: AdoptionDraftItem): string {
    // A long list, such as every country, expands on demand under its count.
    if (item.allowed?.length)
      return item.allowed.length > 10
        ? ""
        : tr("ui.services.adoptionDraft.item.setting.allowed", {
            values: item.allowed.join(", "),
          });
    const limits = [
      item.min === undefined ? "" : `≥ ${item.min}`,
      item.max === undefined ? "" : `≤ ${item.max}`,
    ].filter(Boolean);
    return limits.length > 0
      ? tr("ui.services.adoptionDraft.item.setting.allowed", {
          values: limits.join(", "),
        })
      : "";
  }

  function settingFacts(item: AdoptionDraftItem): string {
    const type = SETTING_TYPES[item.detail ?? ""];
    const unknown = item.unknown ?? {};
    return [
      type ? tr(type) : "",
      unknown.type
        ? tr("ui.services.adoptionDraft.item.setting.typeUnknown")
        : "",
      allowedText(item),
      unknown.allowed
        ? tr("ui.services.adoptionDraft.item.setting.allowedUnknown")
        : "",
      item.required
        ? tr("ui.services.adoptionDraft.item.setting.required")
        : "",
    ]
      .filter(Boolean)
      .join(" · ");
  }

  function itemFacts(item: AdoptionDraftItem): string {
    if (item.kind === "setting") return settingFacts(item);
    const facts: string[] = [];
    const unknown = item.unknown ?? {};
    if (item.version)
      facts.push(
        tr("ui.services.adoptionDraft.item.version", { version: item.version }),
      );
    else if (unknown.version)
      facts.push(tr("ui.services.adoptionDraft.item.versionUnknown"));
    const technical = TECHNICAL[item.detail?.split("/").pop() ?? ""];
    if (technical) facts.push(technical);
    else if (item.kind === "database")
      facts.push(tr("ui.services.adoptionDraft.item.databaseUnknown"));
    const origin = ORIGINS[item.origin ?? ""];
    if (origin) facts.push(tr(origin));
    else if (unknown.origin)
      facts.push(tr("ui.services.adoptionDraft.item.origin.unknown"));
    const location = LOCATIONS[item.location ?? ""];
    if (location) facts.push(tr(location));
    else if (unknown.location)
      facts.push(tr("ui.services.adoptionDraft.item.location.unknown"));
    if (item.devices !== undefined)
      facts.push(
        tr("ui.services.adoptionDraft.item.devices", { count: item.devices }),
      );
    else if (unknown.devices)
      facts.push(tr("ui.services.adoptionDraft.item.devicesUnknown"));
    return facts.join(" · ");
  }

  function originText(row: AdoptionDraftValue): string {
    const reason = REASONS[row.reason_code ?? ""];
    const origin = provenance(row);
    return reason ? `${tr(reason)} ${origin}` : origin;
  }

  function provenance(row: AdoptionDraftValue): string {
    const sourceKey = SOURCES[row.source];
    const source = sourceKey
      ? tr(sourceKey)
      : tr("ui.services.adoptionDraft.unknown");
    const read = row.observed_at
      ? tr("ui.services.adoptionDraft.provenance", {
          source,
          time: formatDateTime(new Date(row.observed_at), {
            dateStyle: "medium",
            timeStyle: "short",
          }),
        })
      : source;
    const validity = VALIDITY[row.validity ?? ""];
    return validity ? `${read} · ${tr(validity)}` : read;
  }

  function decisionText(point: AdoptionDraftDecision): string {
    const key = DECISIONS[point.id];
    const items = (point.subject ?? []).map((item) => {
      const label = point.id === "contents" ? VALUES[item] : undefined;
      return label ? tr(label) : short(item);
    });
    return key ? tr(key, { items: items.join(", ") }) : point.id;
  }
</script>

{#snippet parts(id: string, items: AdoptionDraftItem[])}
  <ul class="mt-2 space-y-2" data-draft-items={id}>
    {#each items as item, index (index)}
      {@const facts = itemFacts(item)}
      <li>
        <span class="block break-words">{itemName(item)}</span>
        {#if facts}<span class="block text-xs text-muted-foreground"
            >{facts}</span
          >{/if}
        {#if item.kind === "setting" && item.allowed && item.allowed.length > 10}
          <details class="mt-1 text-xs text-muted-foreground">
            <summary class="cursor-pointer">
              {tr("ui.services.adoptionDraft.item.setting.allowedCount", {
                count: item.allowed.length,
              })}
            </summary>
            <p class="mt-1 break-words" data-draft-allowed={item.id}>
              {item.allowed.join(", ")}
            </p>
          </details>
        {/if}
      </li>
    {/each}
  </ul>
{/snippet}

<section class="space-y-3" data-testid="service-adoption-draft">
  <h3 class="text-sm font-medium" tabindex="-1" data-adoption-focus="draft">
    {tr("ui.services.adoptionDraft.title")}
  </h3>
  {#if draft.state === "stale"}
    <p
      class="text-sm text-warning"
      role="status"
      tabindex="-1"
      data-adoption-focus="stale"
    >
      {draft.reason_code === "source_changed"
        ? tr("ui.services.adoptionDraft.changed")
        : tr("ui.services.adoptionDraft.notCurrent")}
    </p>
  {/if}
  <dl class="divide-y divide-border/60 text-sm">
    {#each rows as { row, label } (row.id)}
      <div
        class="grid gap-x-4 py-2 sm:grid-cols-[12rem_1fr]"
        data-draft-value={row.id}
        data-draft-status={row.status}
      >
        <dt class="text-muted-foreground">{tr(label)}</dt>
        <dd class="min-w-0">
          <span class="break-words">{valueText(row)}</span>
          <span class="block text-xs text-muted-foreground"
            >{originText(row)}</span
          >
          {#if row.id === "supported_settings" && row.items?.length}
            <details class="mt-2">
              <summary class="cursor-pointer">
                {tr("ui.services.adoptionDraft.showSettings", {
                  version: row.items[0]?.version ?? "",
                })}
              </summary>
              {@render parts(row.id, row.items)}
            </details>
          {:else if row.items?.length}
            {@render parts(row.id, row.items)}
          {/if}
        </dd>
      </div>
    {/each}
  </dl>
  {#if !draft.adoptable}
    <p class="text-sm">
      {draft.readable
        ? tr("ui.services.adoptionDraft.readOnly")
        : tr("ui.services.adoptionDraft.notOperable")}
    </p>
  {/if}
  {#if draft.readable && !analyzed}
    <p class="text-sm">{tr("ui.services.adoptionDraft.inventoryOnly")}</p>
    <p class="text-sm text-muted-foreground">
      {tr("ui.services.adoptionDraft.readScope")}
    </p>
  {/if}
  {#if draft.decisions.length > 0}
    <h3 class="text-sm font-medium">
      {tr("ui.services.adoptionDraft.decisions")}
    </h3>
    {#each draft.decisions as point (point.id)}
      <fieldset
        class="space-y-2 text-sm"
        disabled={disabled || draft.state === "stale"}
        data-draft-decision={point.id}
      >
        <legend class="mb-1 break-words">{decisionText(point)}</legend>
        {#each point.choices as choice (choice)}
          <label class="flex items-center gap-2">
            <input
              type="radio"
              name={`adoption-${point.id}`}
              value={choice}
              checked={choices[point.id] === choice}
              onchange={() => onChoose(point.id, choice)}
            />
            {CHOICES[choice] ? tr(CHOICES[choice]) : choice}
          </label>
        {/each}
      </fieldset>
    {/each}
    {#if draft.state === "current" && (declined || open)}
      <p class="text-sm text-muted-foreground" role="status">
        {declined
          ? tr("ui.services.adoptionDraft.declined")
          : tr("ui.services.adoptionDraft.open")}
      </p>
    {/if}
  {/if}
</section>
