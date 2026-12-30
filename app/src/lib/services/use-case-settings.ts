import {
  formatNumber,
  isMessageKey,
  tr,
  type MessageKey,
} from "#lib/i18n.svelte.js";
import type {
  InstalledWorkloadConfiguration,
  PublicConfigurationSetting,
  PublicSettingValue,
} from "#lib/api/useCaseConfiguration.js";

/**
 * The words of an application setting in the person's language. A setting id
 * means the same in every application, so one entry `configure.setting.<id>`
 * serves them all; a setting the app does not know yet keeps the release's
 * words.
 */
function settingWords(id: string): string | undefined {
  const key = `configure.setting.${id}`;
  return isMessageKey(key) ? tr(key) : undefined;
}

export const settingLabel = (field: PublicConfigurationSetting): string =>
  settingWords(`${field.key}.title`) ?? (field.label || field.key);

export const settingHelp = (
  field: PublicConfigurationSetting,
): string | undefined => settingWords(`${field.key}.help`) ?? field.help;

export function settingUnit(field: PublicConfigurationSetting): string {
  const key = `configure.unit.${field.unit}`;
  return isMessageKey(key) ? tr(key) : (field.unit ?? "");
}

/** One value as a person reads it: an option by its name, a number with its unit. */
export function settingValueText(
  field: PublicConfigurationSetting,
  value: PublicSettingValue,
): string {
  if (typeof value === "boolean") return tr(value ? "switch.on" : "switch.off");
  if (field.options?.length)
    return (
      settingWords(`${field.key}.${value}.title`) ??
      field.option_labels?.[String(value)] ??
      String(value)
    );
  if (typeof value === "number")
    return `${formatNumber(value)} ${settingUnit(field)}`.trim();
  return value || tr("configure.valueEmpty");
}

export function noSettingsReason(
  workload: InstalledWorkloadConfiguration,
): string {
  const key = `configure.noSettings.${workload.alternative}`;
  return isMessageKey(key)
    ? tr(key)
    : (workload.no_settings_reason ?? tr("configure.noFields"));
}

/** Time zones the browser knows, offered while typing; the server decides. */
export const timeZones = (): string[] => Intl.supportedValuesOf("timeZone");

/**
 * Why a value cannot be sent, or undefined. The server applies the same
 * released rules and names the setting when it refuses one.
 */
export function settingProblem(
  field: PublicConfigurationSetting,
  value: PublicSettingValue | undefined,
): string | undefined {
  if (field.type === "number") {
    if (typeof value !== "number" || !Number.isFinite(value))
      return tr("configure.invalidNumber");
    return numberProblem(field, value);
  }
  if (field.type !== "string" || typeof value !== "string" || !value)
    return undefined;
  if (field.max_length && [...value].length > field.max_length)
    return tr("configure.tooLong", { max: formatNumber(field.max_length) });
  if (field.format === "time-zone" && !isTimeZone(value))
    return tr("configure.invalidTimeZone");
  if (field.pattern && !matches(field.pattern, value))
    return tr("configure.invalidForm");
  return undefined;
}

function numberProblem(
  field: PublicConfigurationSetting,
  value: number,
): string | undefined {
  const { min, max, step } = field;
  const outside =
    (min !== undefined && value < min) || (max !== undefined && value > max);
  if (outside) {
    const [key, params]: [MessageKey, Record<string, string>] =
      max === undefined
        ? ["configure.tooSmall", { min: settingValueText(field, min!) }]
        : min === undefined
          ? ["configure.tooLarge", { max: settingValueText(field, max) }]
          : [
              "configure.outOfRange",
              { min: formatNumber(min), max: settingValueText(field, max) },
            ];
    return tr(key, params);
  }
  if (step) {
    const steps = (value - (min ?? 0)) / step;
    if (Math.abs(steps - Math.round(steps)) > 1e-9 * Math.max(1, steps))
      return step === 1
        ? tr("configure.wholeNumber")
        : tr("configure.wrongStep", {
            step: settingValueText(field, step),
            min: formatNumber(min ?? 0),
          });
  }
  return undefined;
}

function isTimeZone(value: string): boolean {
  try {
    new Intl.DateTimeFormat("en", { timeZone: value });
    // The browser also reads offsets such as "+02:00", which no server knows.
    return /^[A-Za-z]/.test(value);
  } catch {
    return false;
  }
}

function matches(pattern: string, value: string): boolean {
  try {
    return new RegExp(`^(?:${pattern})$`, "u").test(value);
  } catch {
    return true;
  }
}
