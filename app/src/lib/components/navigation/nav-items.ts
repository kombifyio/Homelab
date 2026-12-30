/**
 * Product nav config → package NavItems, for both shells.
 *
 * The sidebar and the embedded tab bar used to map separately and each
 * dropped `children`, which is why no flyout ever opened in Homelab. One
 * mapper now carries children (labels localized here), the live preview for
 * the section, and the coach anchor.
 */
import type {
  NavGroup as PackageNavGroup,
  NavItem as PackageNavItem,
  NavPreview,
} from "@kombiverselabs/ui/shell";
import type {
  NavGroup as ProductNavGroup,
  NavItem as ProductNavItem,
} from "#lib/navigation.js";
import { linkHost } from "#lib/rail/arrangement.js";
import { NAVIGATION_GLYPHS } from "#lib/rail/icons.js";
import type { RailSection, RailSectionItem } from "#lib/rail/places.js";
import { stateLabel, tr, type MessageKey } from "#lib/i18n.svelte.js";
import { navPreview } from "#lib/stores/navPreview.svelte.js";

export function navLabel(
  item: Pick<ProductNavItem, "labelKey" | "labelFallback">,
): string {
  const translated = tr(item.labelKey);
  return translated !== item.labelKey ? translated : item.labelFallback;
}

/** The product's title of its group; undefined for a group without one. */
export function groupTitle(
  group: ProductNavGroup | undefined,
): string | undefined {
  return group?.titleKey
    ? text(group.titleKey, group.titleFallback ?? "")
    : undefined;
}

function text(key: MessageKey, fallback: string): string {
  const translated = tr(key);
  return translated !== key ? translated : fallback;
}

/**
 * Live entries per section, from data the layout already loaded. A section
 * still loading shows its empty label rather than a spinner: a flyout is a
 * glance, not a page.
 */
function previewFor(section: string): NavPreview | undefined {
  switch (section) {
    case "services": {
      const services = navPreview.services.data ?? [];
      return {
        caption: text("nav.preview.services", "Services"),
        items: services.map((service) => ({
          label: service.name,
          href: `/services?service=${encodeURIComponent(service.id)}`,
          meta: stateLabel(service.health.state),
        })),
        emptyLabel: text(
          "nav.preview.noServices",
          tr("ui.navItems.noServicesRegisteredYet"),
        ),
      };
    }
    case "monitoring": {
      const active = navPreview.activeAlertCount;
      return {
        caption: text("nav.preview.monitoring", "Monitoring"),
        items: [
          {
            label:
              active > 0
                ? tr("nav.preview.activeAlerts", { count: active })
                : text("nav.preview.noAlerts", "No active alerts."),
            href: "/monitoring#alerts",
          },
        ],
      };
    }
    default:
      return undefined;
  }
}

/**
 * The rail as the person arranged it. The package keys groups by title and
 * entries by address, and a person may use one twice: a repeated title gets an
 * invisible mark, a repeated address in one group shows once.
 */
export function toPackageNavGroups(
  sections: readonly RailSection[],
  collapsed = false,
): PackageNavGroup[] {
  const titles = new Set<string>();
  return sections.map((section) => {
    let title = section.label ?? groupTitle(section.product);
    while (title && titles.has(title)) title += "\u200b";
    if (title) titles.add(title);
    const items = toPackageNavItems(section.items, collapsed);
    return {
      title,
      items: items.filter(
        (item, index) =>
          items.findIndex((other) => other.href === item.href) === index,
      ),
    };
  });
}

/**
 * An own link always says where it goes: its host stands with the name, or in
 * the tooltip and accessible name of a collapsed rail.
 */
export function toPackageNavItems(
  items: readonly RailSectionItem[],
  collapsed = false,
): PackageNavItem[] {
  return items.map((item) => {
    const own = item.icon && NAVIGATION_GLYPHS[item.icon];
    const { entry } = item;
    if (!entry) {
      const host = linkHost(item.url);
      return {
        href: item.url,
        label: collapsed ? `${item.label} (${host})` : item.label,
        compactLabel: item.label,
        kicker: host,
        icon: own ?? NAVIGATION_GLYPHS.link,
        external: true,
      };
    }
    return {
      href: entry.href,
      label: item.label ?? navLabel(entry),
      icon: own ?? entry.icon,
      badge: entry.badge ?? undefined,
      disabled: false,
      external: entry.external,
      anchor: entry.anchor,
      children: entry.children?.map((child) => ({
        href: child.href,
        label: navLabel(child),
        icon: child.icon,
      })),
      preview: previewFor(entry.id),
    };
  });
}
