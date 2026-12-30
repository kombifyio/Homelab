import {
  installsService,
  maturityLabelled,
  type UseCaseCatalogComponent,
} from "#lib/api/useCaseCatalog.js";
import { isMessageKey, tr } from "#lib/i18n.svelte.js";
import { serviceDescription } from "./goal-card-helpers.js";
import sources from "../../../assets/service-previews/sources.json";

// Only URLs for files bundled with this release. The image itself is requested
// when a person inspects an app, never from a publisher's site on hover.
const pictures = import.meta.glob<string>(
  "../../../assets/service-previews/*.webp",
  { eager: true, import: "default", query: "?url" },
);

// The preview and the running Wizard use the same release metadata.
// Inspection says what a choice means, never that it has been saved.
export function serviceStatus(
  app: UseCaseCatalogComponent,
  unavailable: boolean,
  compact = false,
) {
  if (unavailable) return tr("wizard.goals.notInThisRelease");
  if (!installsService(app)) return tr("wizard.appInfo.preference");
  const role =
    app.role === "primary"
      ? tr("wizard.preview.defaultService")
      : tr("wizard.preview.alternative");
  if (!maturityLabelled(app.maturity)) return role;
  const maturity = tr(`wizard.status.${app.maturity}`);
  return compact ? maturity : `${role} · ${maturity}`;
}

export function servicePreview(useCase: string, app: UseCaseCatalogComponent) {
  // A product can serve different purposes, e.g. Paperwork in Mail and Files.
  // An unknown choice from a newer catalog keeps its real name and role.
  const key = `${useCase}-${app.id}`;
  const src = pictures[`../../../assets/service-previews/${key}.webp`];
  const source = Object.hasOwn(sources, key)
    ? sources[key as keyof typeof sources]
    : undefined;
  const word = (field: string) => {
    const id = `wizard.appInfo.${useCase}.${app.id}.${field}`;
    return isMessageKey(id) ? tr(id) : undefined;
  };
  const alt = word("image");
  const first = word("strength");
  const second = word("benefit");
  const caveat = word("limit");
  return {
    description: word("summary") ?? serviceDescription(app.id, app.role),
    picture: src && source && alt ? { src, alt, source } : undefined,
    comparison:
      first && second && caveat ? { first, second, caveat } : undefined,
  };
}
