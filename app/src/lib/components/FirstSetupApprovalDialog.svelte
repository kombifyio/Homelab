<script lang="ts">
  /**
   * What the household owner approves before the first setup of a server that
   * already runs a Home Assistant, or before Docker on their own server is
   * prepared, as the server wrote it. An entry without a text here is shown by
   * its id: nothing they agree to is left out.
   */
  import {
    confirmAccessCommand,
    firstSetup,
    firstSetupServerNames,
  } from "#lib/adoption/first-setup.svelte.js";
  import Modal from "#lib/components/Modal.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import { formatDateTime, tr, type MessageKey } from "#lib/i18n.svelte.js";

  const CHANGES: Record<string, MessageKey> = {
    packages: "firstSetup.change.packages",
    firewall: "firstSetup.change.firewall",
    ssh_login_rules: "firstSetup.change.ssh_login_rules",
    cloud_access: "firstSetup.change.cloud_access",
    login_protection: "firstSetup.change.login_protection",
    security_updates: "firstSetup.change.security_updates",
    kernel_settings: "firstSetup.change.kernel_settings",
    home_services: "firstSetup.change.home_services",
    install_engine: "firstSetup.change.install_engine",
    install_compose: "firstSetup.change.install_compose",
    enable_engine: "firstSetup.change.enable_engine",
    start_engine: "firstSetup.change.start_engine",
  };
  const RETURNS: Record<string, MessageKey> = {
    stays: "firstSetup.return.stays",
    own_file: "firstSetup.return.own_file",
    own_service: "firstSetup.return.own_service",
    service_stays: "firstSetup.return.service_stays",
    replaced: "firstSetup.return.replaced",
    unproven: "firstSetup.return.unproven",
    home_removal: "firstSetup.return.home_removal",
    docker_off: "firstSetup.return.docker_off",
  };
  const DOCKER_STATES: Record<string, MessageKey> = {
    absent: "firstSetup.docker.state.absent",
    stopped: "firstSetup.docker.state.stopped",
    compose_missing: "firstSetup.docker.state.compose_missing",
  };
  const OTHERS: Record<string, MessageKey> = {
    virtual_machines: "firstSetup.docker.other.virtual_machines",
    podman: "firstSetup.docker.other.podman",
    lxc: "firstSetup.docker.other.lxc",
    network_bridge: "firstSetup.docker.other.network_bridge",
  };
  const UNCHANGED: Record<string, MessageKey> = {
    existing_home_assistant: "firstSetup.unchanged.existing_home_assistant",
    existing_home_assistant_data:
      "firstSetup.unchanged.existing_home_assistant_data",
    accounts: "firstSetup.unchanged.accounts",
    ssh_keys: "firstSetup.unchanged.ssh_keys",
  };
  const text = (keys: Record<string, MessageKey>, id: string) =>
    keys[id] ? tr(keys[id]) : id;

  const approval = $derived(firstSetup.open?.approval);
  const docker = $derived(Boolean(approval?.container_runtime?.length));
  const command = $derived(approval ? confirmAccessCommand(approval) : "");
  // Changes with the same way back are listed together.
  const ways = $derived([
    ...new Set(approval?.host_changes.map((change) => change.return)),
  ]);
  // A new document needs a new decision.
  const digest = $derived(approval?.digest);
  let agreedTo = $state("");
  let confirmedFor = $state("");
  let copied = $state("");

  // The names are part of what is approved.
  const names = $derived(approval ? firstSetupServerNames(approval) : {});
  const serverName = (id: string) => names[id] || id;
  // What was measured on each server, one sentence each.
  const measured = $derived(
    (approval?.container_runtime_state ?? []).flatMap((entry) => {
      const server = serverName(entry.server_id);
      const state = DOCKER_STATES[entry.state];
      const others = (sign: string) =>
        Object.entries(entry.other_workloads)
          .filter(([, found]) => found === sign)
          .map(([id]) => text(OTHERS, id))
          .join(", ");
      const [present, unknown] = [others("present"), others("unknown")];
      const sentences = [
        state ? tr(state, { server }) : `${server}: ${entry.state}`,
        entry.unfinished && tr("firstSetup.docker.unfinished", { server }),
        present &&
          tr("firstSetup.docker.others.present", { server, what: present }),
        unknown &&
          tr("firstSetup.docker.others.unknown", { server, what: unknown }),
      ];
      return sentences.flatMap((sentence, index) =>
        sentence ? [{ key: `${entry.server_id} ${index}`, sentence }] : [],
      );
    }),
  );
  const servers = $derived(approval?.server_ids.map(serverName).join(", "));
  // Another signed-in person cannot approve, so they are not named here.
  const decidedBy = $derived(
    (authStore.currentUser?.sub === approval?.decided_by &&
      authStore.userName) ||
      tr("firstSetup.owner"),
  );
  // Enough of the digest to tell two plans apart.
  const planCode = $derived(
    approval?.plan_digest.replace(/^sha256:/, "").slice(0, 12),
  );

  async function copy() {
    try {
      await navigator.clipboard.writeText(command);
      copied = command;
    } catch {
      // The command stays selectable.
    }
  }
</script>

{#if approval}
  <Modal
    title={tr(docker ? "firstSetup.docker.title" : "firstSetup.title")}
    maxWidth="xl"
    testId="first-setup-approval"
    onClose={() => firstSetup.open?.settle(false)}
  >
    <div class="space-y-4 text-sm">
      {#if firstSetup.open?.notice}
        <p role="status">{firstSetup.open.notice}</p>
      {/if}
      <p>
        {tr(docker ? "firstSetup.docker.intro" : "firstSetup.intro", {
          server: servers ?? "",
        })}
      </p>
      {#if docker}
        <div data-testid="first-setup-docker-found">
          <h4 class="text-sm font-medium">{tr("firstSetup.docker.found")}</h4>
          <ul class="mt-1 list-disc space-y-1 ps-5">
            {#each measured as { key, sentence } (key)}
              <li>{sentence}</li>
            {/each}
          </ul>
        </div>
      {/if}
      <dl
        class="grid gap-x-4 gap-y-2 rounded-lg border border-border p-3 sm:grid-cols-[auto_1fr]"
        data-testid="first-setup-facts"
      >
        {#if !docker}
          <dt class="text-muted-foreground">{tr("firstSetup.found")}</dt>
          <dd>
            {#each approval.installations as found, index (found.server_id + found.ref)}
              {@const label = found.name || "Home Assistant"}
              {@const sameLabel = approval.installations.filter(
                (other) =>
                  other.server_id === found.server_id &&
                  (other.name || "Home Assistant") === label,
              )}
              {@const position =
                sameLabel.length > 1
                  ? approval.installations
                      .slice(0, index + 1)
                      .filter(
                        (other) =>
                          other.server_id === found.server_id &&
                          (other.name || "Home Assistant") === label,
                      ).length
                  : 0}
              <span class="block break-words"
                >{position > 0 ? `${label} · #${position}` : label} ({serverName(
                  found.server_id,
                )})</span
              >
            {/each}
          </dd>
          <dt class="text-muted-foreground">{tr("firstSetup.installs")}</dt>
          <dd>
            {tr("firstSetup.installsHomelab", {
              version: approval.stackkits_release,
            })}
          </dd>
        {/if}
        <dt class="text-muted-foreground">{tr("firstSetup.plan")}</dt>
        <dd><code>{planCode}</code></dd>
        <dt class="text-muted-foreground">{tr("firstSetup.decidedBy")}</dt>
        <dd class="break-words">{decidedBy}</dd>
      </dl>
      <div>
        <h4 class="text-sm font-medium">{tr("firstSetup.changes")}</h4>
        {#each ways as way (way)}
          <ul class="mt-2 list-disc space-y-1 ps-5">
            {#each approval.host_changes.filter((change) => change.return === way) as change (change.id)}
              <li>
                {text(CHANGES, change.id)}
                {#if change.where}
                  <code class="block break-all text-xs text-muted-foreground"
                    >{change.where}</code
                  >
                {/if}
              </li>
            {/each}
          </ul>
          <p class="mt-1 ps-5 text-muted-foreground">{text(RETURNS, way)}</p>
        {/each}
        {#if docker}
          <p class="mt-2">{tr("firstSetup.docker.after")}</p>
        {/if}
      </div>
      <div>
        <h4 class="text-sm font-medium">{tr("firstSetup.unchanged")}</h4>
        <ul class="mt-1 list-disc ps-5">
          {#each approval.unchanged as entry (entry)}
            <li>{text(UNCHANGED, entry)}</li>
          {/each}
        </ul>
      </div>
      <div>
        <h4 class="text-sm font-medium">{tr("firstSetup.access")}</h4>
        <p class="mt-1">{tr("firstSetup.accessBody")}</p>
        {#if approval.server_ids.length > 1}
          <p class="mt-1">
            {tr("firstSetup.accessEach", { servers: servers ?? "" })}
          </p>
        {/if}
        <pre
          class="my-2 whitespace-pre-wrap break-all rounded-lg border border-border bg-background p-3 text-xs"
          data-testid="first-setup-access-command">{command}</pre>
        <Button size="sm" onclick={copy}
          >{copied === command
            ? tr("ui.common.copiedCheck")
            : tr("connect.copyCommand")}</Button
        >
        <label class="mt-3 flex items-start gap-2">
          <input
            type="checkbox"
            class="mt-1"
            data-testid="first-setup-access-confirmed"
            bind:checked={
              () => confirmedFor === digest,
              (checked) => (confirmedFor = checked ? (digest ?? "") : "")
            }
          />
          {tr("firstSetup.accessDone")}
        </label>
      </div>
      <p class="text-muted-foreground">
        {tr("firstSetup.approveBy", {
          time: formatDateTime(new Date(approval.approve_by), {
            dateStyle: "medium",
            timeStyle: "short",
          }),
        })}
      </p>
      <label class="flex items-start gap-2">
        <input
          type="checkbox"
          class="mt-1"
          data-testid="first-setup-agree"
          bind:checked={
            () => agreedTo === digest,
            (checked) => (agreedTo = checked ? (digest ?? "") : "")
          }
        />
        {tr("firstSetup.agree")}
      </label>
    </div>
    {#snippet footer()}
      <Button onclick={() => firstSetup.open?.settle(false)}
        >{tr("firstSetup.decline")}</Button
      >
      <Button
        variant="primary"
        testId="first-setup-approve"
        disabled={agreedTo !== digest || confirmedFor !== digest}
        onclick={() => firstSetup.open?.settle(true)}
        >{tr(
          docker ? "firstSetup.docker.approve" : "firstSetup.approve",
        )}</Button
      >
    {/snippet}
  </Modal>
{/if}
