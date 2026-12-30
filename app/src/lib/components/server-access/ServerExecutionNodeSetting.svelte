<script lang="ts">
  import { untrack } from "svelte";
  import { Select } from "@kombiverselabs/ui/primitives";
  import {
    SettingsRow,
    type SettingsRowFact,
  } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import Switch from "#lib/components/ui/Switch.svelte";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";
  import { parseApiError } from "#lib/api/errors.js";
  import {
    EXECUTION_NODE_PERMISSION_MODES,
    getServerExecutionNodeRole,
    setServerExecutionNodeRole,
    type ExecutionNodePermissionMode,
    type ServerExecutionNodeRole,
  } from "#lib/api/server-execution-node.js";

  /**
   * The owner's per-server switch for the AP19.6 execution node role.
   * Only the owner in their own session can switch it on or change its
   * permission mode; every write uses compare-and-set on `revision`.
   */
  let { serverId }: { serverId: string } = $props();

  const MODE_LABELS: Record<ExecutionNodePermissionMode, MessageKey> = {
    supervised: "ui.serverAccess.executionNodeMode.supervised",
    "edit-enabled": "ui.serverAccess.executionNodeMode.editEnabled",
    autonomous: "ui.serverAccess.executionNodeMode.autonomous",
    "full-local": "ui.serverAccess.executionNodeMode.fullLocal",
  };

  let role = $state<ServerExecutionNodeRole | null>(null);
  let loading = $state(true);
  let saving = $state(false);
  let notFound = $state(false);
  let unreadable = $state<MessageKey | null>(null);
  let refused = $state<MessageKey | null>(null);
  let generation = 0;

  const switchId = $derived(`server-execution-node-${serverId}`);
  const modeOptions = $derived(
    EXECUTION_NODE_PERMISSION_MODES.map((mode) => ({
      value: mode,
      label: tr(MODE_LABELS[mode]),
    })),
  );
  const facts = $derived.by<SettingsRowFact[]>(() => {
    if (!role || !role.enabled) return [];
    const items: SettingsRowFact[] = [];
    if (role.environment_id) {
      items.push({
        label: tr("ui.serverAccess.executionNodeEnvFact"),
        value: role.environment_id,
        mono: true,
      });
    }
    if (role.granted_scopes.length > 0) {
      items.push({
        label: tr("ui.serverAccess.executionNodeScopesFact"),
        value: role.granted_scopes.join(", "),
        mono: true,
      });
    }
    if (role.switched_at) {
      items.push({
        label: tr("ui.serverAccess.executionNodeUpdatedFact"),
        value: formatDateTime(role.switched_at),
      });
    }
    return items;
  });

  function reasonOf(cause: unknown): string | undefined {
    const details = parseApiError(cause).details as
      { reason_code?: string } | null | undefined;
    return details?.reason_code;
  }

  function isPermissionMode(
    value: string,
  ): value is ExecutionNodePermissionMode {
    return (EXECUTION_NODE_PERMISSION_MODES as readonly string[]).includes(
      value,
    );
  }

  async function load(): Promise<void> {
    const mine = ++generation;
    loading = true;
    try {
      const next = await getServerExecutionNodeRole(serverId);
      if (mine !== generation) return;
      role = next;
      notFound = false;
      unreadable = null;
    } catch (cause) {
      if (mine !== generation) return;
      role = null;
      if (parseApiError(cause).isNotFound) {
        notFound = true;
        unreadable = null;
      } else {
        notFound = false;
        unreadable =
          reasonOf(cause) === "execution_node_role_state_unavailable"
            ? "ui.serverAccess.executionNodeStateUnavailable"
            : "ui.serverAccess.executionNodeLoadFailed";
      }
    }
    loading = false;
  }

  function reload(): void {
    refused = null;
    void load();
  }

  async function save(
    nextEnabled: boolean,
    nextMode?: ExecutionNodePermissionMode,
  ): Promise<void> {
    if (!role) return;
    const expectedRevision = role.revision;
    const targetMode = nextMode ?? role.permission_mode ?? "supervised";
    const mine = ++generation;
    const server = serverId;
    saving = true;
    refused = null;
    try {
      const saved = await setServerExecutionNodeRole(
        serverId,
        nextEnabled
          ? {
              enabled: true,
              permission_mode: targetMode,
              expected_revision: expectedRevision,
            }
          : {
              enabled: false,
              expected_revision: expectedRevision,
            },
      );
      if (mine !== generation) return;
      role = saved;
      unreadable = null;
    } catch (cause) {
      if (mine !== generation) return;
      const reason = reasonOf(cause);
      if (reason === "owner_session_required" || reason === "actor_not_owner") {
        refused = "ui.serverAccess.executionNodeOwnerOnly";
      } else if (reason === "revision_conflict") {
        refused = "ui.serverAccess.executionNodeRevisionConflict";
      } else {
        refused = "ui.serverAccess.executionNodeNotSaved";
      }
      await load();
      if (server !== serverId) return;
      if (
        role &&
        role.enabled === nextEnabled &&
        (!nextEnabled || role.permission_mode === targetMode)
      ) {
        refused = null;
      }
    }
    saving = false;
  }

  $effect(() => {
    void serverId;
    untrack(() => {
      role = null;
      saving = false;
      notFound = false;
      unreadable = null;
      refused = null;
      void load();
    });
  });
</script>

{#if !notFound}
  <SettingsRow
    label={tr("ui.serverAccess.executionNode")}
    description={tr(unreadable ?? "ui.serverAccess.executionNodeHelp")}
    facts={facts.length > 0 ? facts : undefined}
    for={role ? switchId : undefined}
    align="start"
    narrow="below"
  >
    {#if role}
      <div class="flex flex-wrap items-center gap-3">
        <Switch
          id={switchId}
          testId="server-execution-node-switch"
          checked={role.enabled}
          disabled={saving}
          onchange={(next) => void save(next)}
          onText={tr("switch.on")}
          offText={tr("switch.off")}
        />
        {#if role.enabled}
          <div data-testid="server-execution-node-mode">
            <Select
              label={tr("ui.serverAccess.executionNodeModeLabel")}
              options={modeOptions}
              value={role.permission_mode}
              disabled={saving}
              onchange={(next) => {
                if (isPermissionMode(next) && next !== role?.permission_mode) {
                  void save(true, next);
                }
              }}
            />
          </div>
        {/if}
      </div>
    {:else if loading}
      <span class="text-sm text-muted-foreground" role="status">
        {tr("common.loading")}
      </span>
    {:else}
      <span
        class="text-sm text-muted-foreground"
        role="status"
        data-testid="server-execution-node-unreadable"
      >
        {tr("ui.serverAccess.executionNodeUnreadable")}
      </span>
      <Button variant="secondary" disabled={saving} onclick={reload}>
        {tr("common.retry")}
      </Button>
    {/if}
    {#if refused}
      <p
        class="basis-full text-sm text-destructive"
        role="alert"
        data-testid="server-execution-node-refused"
      >
        {tr(refused)}
      </p>
    {/if}
  </SettingsRow>
{/if}
