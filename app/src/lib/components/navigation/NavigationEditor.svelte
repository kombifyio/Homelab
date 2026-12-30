<script lang="ts">
  /**
   * The edit mode of the rail. It stands in the rail's place and lists every
   * entry, hidden ones included: order (drag, or the arrow keys on the
   * handle), groups, names, icons, own links, undo and reset. Every change
   * applies at once and is stored in the account's navigation.
   */
  import { onMount, tick } from "svelte";
  import {
    Check,
    Eye,
    EyeOff,
    FolderPlus,
    GripVertical,
    Link as LinkIcon,
    Pencil,
    RotateCcw,
    Undo2,
  } from "@lucide/svelte";
  import { Select } from "@kombiverselabs/ui/primitives";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { START_PAGE_HREF } from "#lib/navigation.js";
  import {
    addGroup,
    addLink,
    cleanLabel,
    cleanUrl,
    hidePlace,
    isLinkLabel,
    isOwnGroupId,
    linkHost,
    moveGroup,
    moveItem,
    NAVIGATION_ICONS,
    NAVIGATION_LIMITS,
    newNavigationId,
    placeItem,
    removeGroup,
    removeLink,
    renameGroup,
    renameItem,
    resetRail,
    setItemIcon,
    showPlace,
    updateLink,
    type NavigationIcon,
  } from "#lib/rail/arrangement.js";
  import {
    editorGroups,
    followDrag,
    groupTargetAt,
    isRailChanged,
    itemTargetAt,
    placeGroup,
    type EditorGroup,
    type EditorItem,
    type ItemTarget,
  } from "#lib/rail/editing.js";
  import { NAVIGATION_GLYPHS } from "#lib/rail/icons.js";
  import {
    availablePlaces,
    DEFAULT_RAIL,
    railEntry,
    railGroup,
  } from "#lib/rail/places.js";
  import type { NavigationEdit } from "#lib/rail/store.js";
  import { accountNavigation } from "#lib/stores/accountNavigation.svelte.js";
  import { features } from "#lib/stores/features.js";
  import { groupTitle, navLabel } from "./nav-items.js";

  let { width = 256, phone = false }: { width?: number; phone?: boolean } =
    $props();

  const RAIL = "homelab";
  /** 304 px, and more for somebody who reads with larger letters. */
  const MIN_WIDTH = "19rem";
  const uid = $props.id();

  const available = $derived.by(() => {
    void $features;
    return availablePlaces(features.isEnabled, phone);
  });
  const record = $derived(accountNavigation.current);
  const groups = $derived(
    editorGroups(RAIL, record.navigation, DEFAULT_RAIL, available),
  );
  const iconNames = $derived(tr("nav.edit.icons").split(/[,،、] ?/u));

  let list = $state<HTMLElement>();
  let done = $state<HTMLButtonElement>();
  let foot = $state<HTMLElement>();
  /** The entry or group whose fields are open. */
  let opened = $state<string | null>(null);
  let adding = $state<"link" | "group" | null>(null);
  let newName = $state("");
  let newAddress = $state("");
  /** The rule a field breaks; `linkName`: it reads like another address. */
  let invalid = $state<"name" | "linkName" | "address" | null>(null);
  const nameProblem = $derived(
    invalid === "name"
      ? tr("nav.edit.nameInvalid")
      : invalid === "linkName"
        ? tr("nav.edit.linkNameInvalid")
        : null,
  );
  let dragged = $state<string | null>(null);
  let itemTarget = $state<ItemTarget | null>(null);
  /** The group a dragged group would stand before; "" is the end. */
  let groupTarget = $state<string | null>(null);
  let announcement = $state("");
  /** The entry or group whose row had the focus last. */
  let kept: string | undefined;

  const focusDone = () => done?.focus({ preventScroll: true });

  onMount(focusDone);

  /** Undo and Reset switch themselves off: the keyboard goes on from Done. */
  async function undo() {
    announcement = "";
    await accountNavigation.undo();
    if (!record.canUndo) focusDone();
  }

  function reset() {
    announcement = "";
    focusDone();
    void edit((from) => resetRail(RAIL, from));
  }

  const nameOf = (item: EditorItem) => {
    const entry = railEntry(item.id);
    return item.label ?? (entry ? navLabel(entry) : item.id);
  };
  const originalName = (item: EditorItem) => {
    const entry = railEntry(item.id);
    return entry ? navLabel(entry) : "";
  };
  const iconOf = (item: EditorItem) =>
    (item.icon && NAVIGATION_GLYPHS[item.icon]) ??
    railEntry(item.id)?.icon ??
    LinkIcon;
  const titleOf = (group: EditorGroup) =>
    group.label ?? groupTitle(railGroup(group.id)) ?? tr("nav.edit.mainGroup");
  const shown = (id: string) => id.startsWith("link:") || available(id);

  async function edit(change: NavigationEdit) {
    await accountNavigation.edit(change);
    if (record.problem) await takenBack();
  }

  async function finish() {
    accountNavigation.editing = false;
    await tick();
    // The start page is always in the rail; the account menu that led here
    // would open on focus.
    const start = document.querySelector<HTMLElement>(
      `[data-nav-entry] a[href="${START_PAGE_HREF}"]`,
    );
    start?.focus({ preventScroll: true });
    start?.scrollIntoView({ block: "nearest" });
  }

  function open(id: string | null) {
    opened = opened === id ? null : id;
    adding = null;
    invalid = null;
    // The fields of a row at the end of the list open below what is visible.
    if (opened)
      void tick().then(() =>
        list?.querySelector(".fields")?.scrollIntoView({ block: "nearest" }),
      );
  }

  /**
   * A moved row is a new place in the page, and what closes or removes itself
   * is gone: the keyboard goes on from the handle or the pencil of a row.
   */
  async function keepFocus(
    id: string | undefined,
    button: "navHandle" | "navPencil" = "navHandle",
  ) {
    kept = id;
    await tick();
    const target = [
      ...(list?.querySelectorAll<HTMLElement>("button") ?? []),
    ].find((element) => id && element.dataset[button] === id);
    if (!target) return focusDone();
    target.focus({ preventScroll: true });
    target.scrollIntoView({ block: "nearest" });
  }

  /** A step that was not saved: its row stands at its old place again. */
  async function takenBack() {
    announcement = "";
    await tick();
    if (document.activeElement === document.body) void keepFocus(kept);
  }

  function announceItem(id: string) {
    for (const group of groups) {
      const at = group.items.findIndex((item) => item.id === id);
      if (at < 0) continue;
      announcement = tr("nav.edit.moved", {
        name: nameOf(group.items[at]!),
        group: titleOf(group),
        position: at + 1,
        count: group.items.length,
      });
    }
  }

  function announceGroup(id: string) {
    const at = groups.findIndex((group) => group.id === id);
    if (at < 0) return;
    announcement = tr("nav.edit.groupMoved", {
      name: titleOf(groups[at]!),
      position: at + 1,
      count: groups.length,
    });
  }

  const direction = (event: KeyboardEvent): -1 | 1 | null =>
    event.key === "ArrowUp" ? -1 : event.key === "ArrowDown" ? 1 : null;

  function stepItem(event: KeyboardEvent, id: string) {
    const delta = direction(event);
    if (!delta) return;
    event.preventDefault();
    void edit((from) => moveItem(RAIL, from, DEFAULT_RAIL, id, delta, shown));
    announceItem(id);
    void keepFocus(id);
  }

  function stepGroup(event: KeyboardEvent, id: string) {
    const delta = direction(event);
    if (!delta) return;
    event.preventDefault();
    void edit((from) => moveGroup(RAIL, from, DEFAULT_RAIL, id, delta));
    announceGroup(id);
    void keepFocus(id);
  }

  function dragItem(event: PointerEvent, id: string) {
    const area = list;
    if (!area) return;
    followDrag(
      event,
      area,
      (y) => {
        dragged = id;
        itemTarget = itemTargetAt(area, y);
      },
      (y) => {
        const target = y === null ? null : itemTargetAt(area, y);
        dragged = null;
        itemTarget = null;
        if (!target) return;
        void edit((from) =>
          placeItem(RAIL, from, DEFAULT_RAIL, id, target.group, target.before),
        );
        announceItem(id);
        void keepFocus(id);
      },
    );
  }

  function dragGroup(event: PointerEvent, id: string) {
    const area = list;
    if (!area) return;
    followDrag(
      event,
      area,
      (y) => {
        dragged = id;
        groupTarget = groupTargetAt(area, y) ?? "";
      },
      (y) => {
        dragged = null;
        groupTarget = null;
        if (y === null) return;
        const before = groupTargetAt(area, y);
        void edit((from) => placeGroup(RAIL, from, DEFAULT_RAIL, id, before));
        announceGroup(id);
        void keepFocus(id);
      },
    );
  }

  // An edit may be applied more than once: it never reads the row it came from.
  const setName = (id: string, label: string | null) =>
    void edit((from) => renameItem(from, id, label));
  const setIcon = (id: string, icon: NavigationIcon | null) =>
    void edit((from) => setItemIcon(from, id, icon));

  /** Into another group, at its end. */
  async function changeGroup(id: string, groupId: string) {
    void edit((from) => placeItem(RAIL, from, DEFAULT_RAIL, id, groupId, null));
    announceItem(id);
    await tick();
    list?.querySelector<HTMLElement>(`[data-nav-item="${id}"] select`)?.focus();
  }

  function toggleShown(item: EditorItem) {
    const { id, hidden } = item;
    void edit((from) => (hidden ? showPlace(from, id) : hidePlace(from, id)));
    if (hidden) announceItem(id);
    else announcement = `${nameOf(item)}: ${tr("nav.edit.hidden")}`;
  }

  function rename(item: EditorItem, value: string) {
    const label = cleanLabel(value);
    // An empty field, or the product's own word, gives a place its name back.
    const original =
      !item.url && (value.trim() === "" || label === originalName(item));
    if (!label && !original) invalid = "name";
    else if (label && item.url && !isLinkLabel(label, item.url))
      invalid = "linkName";
    else invalid = null;
    if (!invalid) setName(item.id, original ? null : label);
  }

  function changeAddress(item: EditorItem, value: string) {
    const url = cleanUrl(value);
    if (!url) invalid = "address";
    else if (!isLinkLabel(nameOf(item), url)) invalid = "linkName";
    else invalid = null;
    if (url && !invalid)
      void edit((from) =>
        updateLink(from, item.id.slice("link:".length), { url }),
      );
  }

  /** The keyboard goes on from what takes the link's place. */
  function dropLink(id: string) {
    const rows = groups.flatMap((group) => [
      group.id,
      ...group.items.map((item) => item.id),
    ]);
    const at = rows.indexOf(id);
    open(null);
    void edit((from) => removeLink(from, id.slice("link:".length)));
    void keepFocus(rows[at + 1] ?? rows[at - 1]);
  }

  /** ... and from the group that takes over the entries. */
  function dropGroup(id: string) {
    const at = groups.findIndex((group) => group.id === id);
    const heir = groups[at - 1] ?? groups[at + 1];
    open(null);
    void edit((from) => removeGroup(RAIL, from, DEFAULT_RAIL, id));
    void keepFocus(heir?.id);
  }

  function renameSection(group: EditorGroup, value: string) {
    const label = cleanLabel(value);
    const own = isOwnGroupId(group.id);
    const original =
      !own &&
      (value.trim() === "" || label === groupTitle(railGroup(group.id)));
    invalid = label || original ? null : "name";
    if (!invalid)
      void edit((from) =>
        renameGroup(
          RAIL,
          from,
          DEFAULT_RAIL,
          group.id,
          original ? null : label,
        ),
      );
  }

  function startAdding(kind: "link" | "group") {
    adding = kind;
    opened = null;
    invalid = null;
    newName = "";
    newAddress = "";
    void tick().then(() => document.getElementById(`${uid}-new`)?.focus());
  }

  async function stopAdding() {
    const button = `.add-${adding}`;
    adding = null;
    invalid = null;
    await tick();
    foot?.querySelector<HTMLElement>(button)?.focus();
  }

  /** The field that has to change gets the focus. */
  async function refuse(why: typeof invalid) {
    invalid = why;
    await tick();
    foot?.querySelector<HTMLElement>("[aria-invalid]")?.focus();
  }

  function add(event: SubmitEvent) {
    event.preventDefault();
    const label = cleanLabel(newName);
    if (!label) return void refuse("name");
    if (adding === "group") {
      const id = newNavigationId("grp");
      void edit((from) => addGroup(RAIL, from, DEFAULT_RAIL, { id, label }));
      void keepFocus(id);
    } else {
      const url = cleanUrl(newAddress);
      if (!url) return void refuse("address");
      if (!isLinkLabel(label, url)) return void refuse("linkName");
      const id = newNavigationId("lnk");
      void edit((from) =>
        addLink(RAIL, from, DEFAULT_RAIL, { id, label, url }),
      );
      void keepFocus(`link:${id}`);
    }
    adding = null;
    invalid = null;
  }

  function leaveOnEscape(event: KeyboardEvent) {
    if (event.key !== "Escape" || event.isComposing) return;
    event.preventDefault();
    // The phone's drawer stays open: this only leaves what is open in it.
    event.stopPropagation();
    if (opened) {
      void keepFocus(opened, "navPencil");
      open(null);
    } else if (adding) void stopAdding();
    else void finish();
  }

  /** Enter saves a field; Escape gives it its value back before it closes. */
  function fieldKeys(event: KeyboardEvent, value: string) {
    if (event.isComposing) return;
    const field = event.currentTarget as HTMLInputElement;
    if (event.key === "Escape") field.value = value;
    if (event.key !== "Enter") return;
    field.blur();
    field.focus();
  }

  /** Saves a field and shows what was saved: trimmed, or the original again. */
  async function commit(
    event: Event,
    save: (value: string) => void,
    value: () => string,
  ) {
    const field = event.currentTarget as HTMLInputElement;
    save(field.value);
    await tick();
    if (!invalid) field.value = value();
  }
</script>

{#snippet nameField(id: string, value: string, save: (value: string) => void)}
  <label class="field">
    <span>{tr("nav.edit.name")}</span>
    <input
      {id}
      type="text"
      {value}
      maxlength={NAVIGATION_LIMITS.label}
      autocomplete="off"
      aria-invalid={nameProblem ? "true" : undefined}
      onkeydown={(event) => fieldKeys(event, value)}
      onchange={(event) => commit(event, save, () => value)}
    />
  </label>
  {#if nameProblem}
    <p class="problem" role="alert">{nameProblem}</p>
  {/if}
{/snippet}

<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<aside
  data-kx="navigation"
  class="editor sidebar kx-rail-edge flex h-full flex-col"
  aria-label={tr("nav.edit.title")}
  data-testid="navigation-editor"
  style="width: max({width}px, {MIN_WIDTH})"
  onkeydown={leaveOnEscape}
>
  <header>
    <h2>{tr("nav.edit.title")}</h2>
    <button
      type="button"
      class="tool"
      data-kx="control"
      disabled={!record.canUndo}
      aria-label={tr("nav.edit.undo")}
      title={tr("nav.edit.undo")}
      onclick={undo}
    >
      <Undo2 class="h-4 w-4" aria-hidden="true" />
    </button>
    <button
      type="button"
      class="tool"
      data-kx="control"
      disabled={!isRailChanged(RAIL, record.navigation)}
      aria-label={tr("nav.edit.reset")}
      title={tr("nav.edit.resetHint")}
      onclick={reset}
    >
      <RotateCcw class="h-4 w-4" aria-hidden="true" />
    </button>
    <button
      bind:this={done}
      type="button"
      class="tool"
      data-kx="control"
      data-variant="primary"
      aria-label={tr("nav.edit.done")}
      title={tr("nav.edit.done")}
      data-testid="navigation-editor-done"
      onclick={finish}
    >
      <Check class="h-4 w-4" aria-hidden="true" />
    </button>
  </header>
  {#if record.problem}
    <p class="problem banner" role="alert">
      {tr(
        record.problem === "save"
          ? "nav.edit.problemSave"
          : "nav.edit.problemChanged",
      )}
    </p>
  {/if}

  <div class="list" bind:this={list}>
    {#each groups as group (group.id)}
      {@const title = titleOf(group)}
      <section
        data-nav-group={group.id}
        class:dragged={dragged === group.id}
        class:before={groupTarget === group.id && dragged !== group.id}
        aria-label={title}
      >
        <div class="group-head">
          <button
            type="button"
            class="handle"
            data-nav-handle={group.id}
            aria-label={tr("nav.edit.move", { name: title })}
            aria-describedby="{uid}-hint"
            title={tr("nav.edit.moveHint")}
            onpointerdown={(event) => dragGroup(event, group.id)}
            onkeydown={(event) => stepGroup(event, group.id)}
          >
            <GripVertical size={14} aria-hidden="true" />
          </button>
          <span class="group-title" dir="auto">{title}</span>
          <button
            type="button"
            class="action"
            data-nav-pencil={group.id}
            aria-label={tr("nav.edit.change", { name: title })}
            title={tr("nav.edit.change", { name: title })}
            aria-expanded={opened === group.id}
            onclick={() => open(group.id)}
          >
            <Pencil size={14} aria-hidden="true" />
          </button>
        </div>
        {#if opened === group.id}
          <div class="fields">
            {@render nameField(
              `${uid}-${group.id}`,
              group.label ?? groupTitle(railGroup(group.id)) ?? "",
              (value) => renameSection(group, value),
            )}
            {#if isOwnGroupId(group.id)}
              <button
                type="button"
                class="text"
                onclick={() => dropGroup(group.id)}
                >{tr("nav.edit.removeGroup")}</button
              >
            {/if}
          </div>
        {/if}
        <ul>
          {#each group.items as item (item.id)}
            {@const name = nameOf(item)}
            {@const Icon = iconOf(item)}
            <li
              data-nav-item={item.id}
              class:dragged={dragged === item.id}
              class:before={dragged !== item.id &&
                itemTarget?.group === group.id &&
                itemTarget.before === item.id}
              class:hidden-place={item.hidden}
            >
              <div class="row">
                <button
                  type="button"
                  class="handle"
                  data-nav-handle={item.id}
                  aria-label={tr("nav.edit.move", { name })}
                  aria-describedby="{uid}-hint"
                  title={tr("nav.edit.moveHint")}
                  onpointerdown={(event) => dragItem(event, item.id)}
                  onkeydown={(event) => stepItem(event, item.id)}
                >
                  <GripVertical size={14} aria-hidden="true" />
                </button>
                <Icon class="h-[18px] w-[18px] shrink-0" />
                <span class="name">
                  <span class="words" dir="auto" title={name}>{name}</span>
                  <!-- A link never hides where it goes: the host wraps, it is never cut. -->
                  {#if item.url}<span class="host"
                      ><bdi dir="ltr">{linkHost(item.url)}</bdi></span
                    >{/if}
                </span>
                <button
                  type="button"
                  class="action"
                  data-nav-pencil={item.id}
                  aria-label={tr("nav.edit.change", { name })}
                  title={tr("nav.edit.change", { name })}
                  aria-expanded={opened === item.id}
                  onclick={() => open(item.id)}
                >
                  <Pencil size={14} aria-hidden="true" />
                </button>
                {#if !item.url}
                  {@const words = tr(
                    item.required
                      ? "nav.edit.required"
                      : item.hidden
                        ? "nav.edit.show"
                        : "nav.edit.hide",
                    { name },
                  )}
                  <button
                    type="button"
                    class="action"
                    disabled={item.required}
                    aria-label={words}
                    title={words}
                    onclick={() => toggleShown(item)}
                  >
                    {#if item.hidden}
                      <EyeOff size={15} aria-hidden="true" />
                    {:else}
                      <Eye size={15} aria-hidden="true" />
                    {/if}
                  </button>
                {/if}
              </div>
              {#if opened === item.id}
                <div class="fields">
                  {@render nameField(`${uid}-${item.id}`, name, (value) =>
                    rename(item, value),
                  )}
                  {#if item.label && !item.url}
                    <button
                      type="button"
                      class="text"
                      onclick={() => {
                        setName(item.id, null);
                        void keepFocus(item.id, "navPencil");
                      }}
                      >{tr("nav.edit.originalName", {
                        name: originalName(item),
                      })}</button
                    >
                  {/if}
                  {#if item.url}
                    <label class="field">
                      <span>{tr("nav.edit.address")}</span>
                      <input
                        type="url"
                        dir="ltr"
                        value={item.url}
                        maxlength={NAVIGATION_LIMITS.url}
                        aria-invalid={invalid === "address"
                          ? "true"
                          : undefined}
                        onkeydown={(event) => fieldKeys(event, item.url ?? "")}
                        onchange={(event) =>
                          commit(
                            event,
                            (value) => changeAddress(item, value),
                            () => item.url ?? "",
                          )}
                      />
                    </label>
                    {#if invalid === "address"}
                      <p class="problem" role="alert">
                        {tr("nav.edit.addressInvalid")}
                      </p>
                    {/if}
                  {/if}
                  {#if groups.length > 1}
                    <Select
                      width="fill"
                      label={tr("nav.edit.group")}
                      options={groups.map((other) => ({
                        value: other.id,
                        label: titleOf(other),
                      }))}
                      value={group.id}
                      onchange={(groupId) => changeGroup(item.id, groupId)}
                    />
                  {/if}
                  <div
                    class="icons"
                    role="group"
                    aria-label={tr("nav.edit.icon")}
                  >
                    {#each NAVIGATION_ICONS as icon, index (icon)}
                      {@const Glyph = NAVIGATION_GLYPHS[icon]}
                      <button
                        type="button"
                        aria-label={iconNames[index]}
                        title={iconNames[index]}
                        aria-pressed={item.icon === icon}
                        onclick={() => setIcon(item.id, icon)}
                      >
                        <Glyph class="h-4 w-4" />
                      </button>
                    {/each}
                  </div>
                  {#if item.icon}
                    <button
                      type="button"
                      class="text"
                      onclick={() => {
                        setIcon(item.id, null);
                        void keepFocus(item.id, "navPencil");
                      }}>{tr("nav.edit.originalIcon")}</button
                    >
                  {/if}
                  {#if item.url}
                    <button
                      type="button"
                      class="text"
                      onclick={() => dropLink(item.id)}
                      >{tr("nav.edit.removeLink")}</button
                    >
                  {/if}
                </div>
              {/if}
            </li>
          {/each}
          {#if group.items.length === 0 || (itemTarget?.group === group.id && itemTarget.before === null)}
            <li
              class="empty"
              class:before={itemTarget?.group === group.id &&
                itemTarget.before === null}
              aria-hidden={group.items.length > 0 ? "true" : undefined}
            >
              {#if group.items.length === 0}{tr("nav.edit.emptyGroup")}{/if}
            </li>
          {/if}
        </ul>
      </section>
    {/each}
    <div class="end" class:before={groupTarget === ""}></div>
  </div>

  <footer bind:this={foot}>
    {#if adding}
      <form onsubmit={add} class="fields" novalidate>
        <label class="field">
          <span>{tr("nav.edit.name")}</span>
          <input
            id="{uid}-new"
            type="text"
            bind:value={newName}
            maxlength={NAVIGATION_LIMITS.label}
            autocomplete="off"
            aria-invalid={nameProblem ? "true" : undefined}
          />
        </label>
        {#if nameProblem}
          <p class="problem" role="alert">{nameProblem}</p>
        {/if}
        {#if adding === "link"}
          <label class="field">
            <span>{tr("nav.edit.address")}</span>
            <input
              type="url"
              dir="ltr"
              bind:value={newAddress}
              placeholder="https://"
              maxlength={NAVIGATION_LIMITS.url}
              aria-invalid={invalid === "address" ? "true" : undefined}
            />
          </label>
          {#if invalid === "address"}
            <p class="problem" role="alert">{tr("nav.edit.addressInvalid")}</p>
          {/if}
        {/if}
        <div class="adds">
          <Button size="sm" variant="primary" type="submit"
            >{tr("nav.edit.add")}</Button
          >
          <Button size="sm" variant="ghost" onclick={stopAdding}
            >{tr("nav.edit.cancel")}</Button
          >
        </div>
      </form>
    {:else}
      <div class="adds">
        <Button
          size="sm"
          class="add-link"
          disabled={(record.navigation?.links.length ?? 0) >=
            NAVIGATION_LIMITS.links}
          onclick={() => startAdding("link")}
        >
          <LinkIcon size={15} aria-hidden="true" />{tr("nav.edit.addLink")}
        </Button>
        <Button
          size="sm"
          class="add-group"
          disabled={groups.length >= NAVIGATION_LIMITS.groupsPerRail}
          onclick={() => startAdding("group")}
        >
          <FolderPlus size={15} aria-hidden="true" />{tr("nav.edit.addGroup")}
        </Button>
      </div>
    {/if}
    {#if groups.some((group) => group.items.some((item) => item.hidden))}
      <p class="hint">{tr("nav.edit.hiddenHint")}</p>
    {/if}
    {#if record.loaded && record.place === "device"}
      <p class="hint">{tr("nav.edit.deviceOnly")}</p>
    {/if}
  </footer>

  <p class="sr-only" id="{uid}-hint">{tr("nav.edit.moveHint")}</p>
  <p class="sr-only" aria-live="polite">{announcement}</p>
</aside>

<style>
  /* The rail's own material (`data-kx="navigation"`) and row measures; only
     the controls of the edit mode are drawn here. */
  .editor {
    color: var(--foreground);
    font-size: 0.875rem;
  }
  /* The rail mutes its controls; a filled one keeps its own light label. */
  .editor :global([data-variant="primary"]) {
    --kx-navigation-muted: var(--primary-fill-foreground, oklch(0.985 0 0));
  }
  header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem;
    min-height: 64px;
    padding: 0.75rem;
  }
  h2 {
    flex: 1 1 7rem;
    min-width: 0;
    font-family: var(--kx-font-display);
    font-size: 1rem;
    font-weight: 700;
    line-height: 1.2;
  }
  .tool {
    display: inline-grid;
    flex: none;
    place-items: center;
    width: 2.25rem;
    height: 2.25rem;
    border-radius: var(--radius-button);
  }
  .tool:disabled {
    opacity: 0.45;
  }
  .list {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    padding: 0.25rem 0.75rem;
  }
  section {
    position: relative;
    padding-bottom: 0.5rem;
  }
  .group-head,
  .row {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    user-select: none;
  }
  .group-title {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    color: var(--muted-foreground);
    font-size: 0.625rem;
    font-weight: 600;
    letter-spacing: 0.08em;
    text-align: -webkit-match-parent;
    text-align: match-parent;
    text-overflow: ellipsis;
    text-transform: uppercase;
    white-space: nowrap;
  }
  li {
    position: relative;
  }
  .row {
    min-height: 40px;
    padding-block: 0.25rem;
    border-radius: 12px;
  }
  .row:hover {
    background: color-mix(in oklab, var(--foreground) 6%, transparent);
  }
  .name {
    display: grid;
    flex: 1;
    min-width: 0;
    line-height: 1.25;
  }
  /* A name in another script is cut at its own end, on the page's side. */
  .words {
    overflow: hidden;
    font-weight: 500;
    text-align: -webkit-match-parent;
    text-align: match-parent;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .host {
    color: var(--muted-foreground);
    font-size: 0.6875rem;
    overflow-wrap: anywhere;
  }
  .hidden-place .row > :global(svg),
  .hidden-place .name {
    opacity: 0.6;
  }
  .handle,
  .action {
    display: grid;
    flex: none;
    place-items: center;
    width: 28px;
    height: 32px;
    border-radius: 8px;
    color: var(--muted-foreground);
  }
  .handle {
    width: 22px;
    cursor: grab;
    touch-action: none;
  }
  .action {
    margin-inline-start: -0.375rem;
  }
  .action:hover:not(:disabled),
  .action[aria-expanded="true"],
  .handle:hover {
    color: var(--foreground);
  }
  .action:disabled {
    opacity: 0.35;
  }
  .dragged {
    opacity: 0.4;
  }
  .editor:has(.dragged),
  .editor:has(.dragged) * {
    cursor: grabbing;
  }
  /* Where the dragged entry lands. */
  .before::before {
    position: absolute;
    top: -1px;
    right: 0;
    left: 0;
    height: 2px;
    border-radius: 2px;
    background: var(--primary);
    content: "";
  }
  .empty {
    min-height: 4px;
    padding-inline: 1.875rem;
    color: var(--muted-foreground);
    font-size: 0.8125rem;
  }
  .end {
    position: relative;
    height: 2px;
  }
  .fields {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 0.6rem;
    padding: 0.25rem 0 0.75rem;
    padding-inline-start: 1.875rem;
    /* Its row stays above it. */
    scroll-margin-top: 5rem;
  }
  footer {
    display: grid;
    gap: 0.5rem;
    padding: 0.75rem;
  }
  footer .fields {
    padding: 0;
  }
  .adds {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
  }
  .field {
    display: grid;
    gap: 0.35rem;
    width: 100%;
    color: var(--muted-foreground);
    font-size: 0.8rem;
  }
  .field input {
    width: 100%;
    min-height: 2.5rem;
    padding-inline: 0.75rem;
    border: 1px solid var(--border);
    border-radius: var(--radius-button);
    background: var(--background);
    color: var(--foreground);
    font-size: 0.875rem;
  }
  .field input[aria-invalid] {
    border-color: var(--destructive);
  }
  .icons {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(30px, 1fr));
    gap: 2px;
    width: 100%;
  }
  .icons button {
    display: grid;
    place-items: center;
    height: 32px;
    border: 1px solid transparent;
    border-radius: 8px;
    color: var(--muted-foreground);
  }
  .icons button:hover {
    color: var(--foreground);
  }
  .icons button[aria-pressed="true"] {
    border-color: var(--primary);
    color: var(--foreground);
  }
  .text {
    color: var(--muted-foreground);
    font-size: 0.8125rem;
    text-align: start;
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  .text:hover {
    color: var(--foreground);
  }
  .problem {
    color: var(--destructive);
    font-size: 0.8125rem;
    line-height: 1.35;
  }
  .banner {
    padding: 0 0.75rem 0.5rem;
  }
  .hint {
    color: var(--muted-foreground);
    font-size: 0.75rem;
    line-height: 1.35;
  }
  button:focus-visible,
  input:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 1px;
  }
  @media (pointer: coarse) {
    .row,
    .group-head {
      min-height: 44px;
    }
    .handle,
    .action,
    .tool,
    .icons button {
      height: 44px;
    }
    .tool {
      width: 44px;
    }
    .handle {
      width: 28px;
    }
    .action {
      width: 36px;
    }
    .text,
    .adds :global(button) {
      min-height: 44px;
    }
    /* A phone zooms into a field with smaller letters. */
    .field input,
    .fields :global(select) {
      font-size: 1rem;
    }
  }
</style>
