/**
 * Step validation shared between the wizard shell and its fields.
 *
 * The wizard owns what is missing; a field only reports that it is the one
 * that is wrong (`aria-invalid`) and points at its message
 * (`aria-describedby`). Outside a wizard no context exists and every field
 * reads as valid, so shared field components stay usable elsewhere.
 */
import { getContext, onMount, setContext, tick } from "svelte";
import type { CreationIssueField } from "#lib/creation/core/validation.js";

export type WizardFieldId = CreationIssueField;

export interface WizardIssue {
  field: WizardFieldId;
  message: string;
}

export interface WizardValidation {
  /** Unanswered questions stay quiet until the person tries to continue. */
  readonly attempted: boolean;
  readonly issues: readonly WizardIssue[];
  readonly retry?: Partial<
    Record<WizardFieldId, (signal: AbortSignal) => Promise<void>>
  >;
}

const CONTEXT_KEY = Symbol("wizard-validation");

interface ValidationContext {
  validation: WizardValidation;
  reveal: Map<WizardFieldId, () => void>;
}

/** Resolve inside this frame only, after any step or disclosure change. */
export function provideWizardValidation(validation: WizardValidation) {
  const reveal = new Map<WizardFieldId, () => void>();
  setContext<ValidationContext>(CONTEXT_KEY, { validation, reveal });
  return async (getScope: () => HTMLElement | undefined) => {
    await tick();
    const first = validation.issues[0]?.field;
    if (!first || !validation.attempted) return;
    const open = reveal.get(first);
    if (open) {
      open();
      await tick();
    }
    const scope = getScope();
    if (!scope || !validation.attempted) return;
    for (const { field } of validation.issues) {
      const id = wizardFieldErrorId(field);
      const invalid = scope.querySelector<HTMLElement>(
        `[aria-describedby~="${id}"]`,
      );
      const control = invalid?.matches("input, select, textarea, button")
        ? invalid
        : (invalid?.querySelector<HTMLElement>(
            ":is(input:checked, button[aria-pressed=true]):enabled",
          ) ??
          invalid?.querySelector<HTMLElement>(
            "input:enabled, select:enabled, textarea:enabled, button:enabled",
          ));
      if (control?.matches(":enabled") && control.getClientRects().length)
        return control;
      const message = scope.querySelector<HTMLElement>(`#${id}`);
      if (message?.getClientRects().length) return message;
    }
  };
}

/** A hidden field can ask its parent to open a tab on each blocked attempt. */
export function revealWizardFields(fields: WizardFieldId[], open: () => void) {
  const context = getContext<ValidationContext | undefined>(CONTEXT_KEY);
  if (!context) return;
  onMount(() => {
    for (const field of fields) context.reveal.set(field, open);
    return () => {
      for (const field of fields) context.reveal.delete(field);
    };
  });
}

/** The id of the visible message that belongs to one field. */
export function wizardFieldErrorId(field: WizardFieldId): string {
  return `wizard-error-${field}`;
}

export interface WizardFieldState {
  readonly invalid: boolean;
  readonly message: string;
  readonly errorId: string;
  readonly retry?: (signal: AbortSignal) => Promise<void>;
  /** Joins the field's own hint ids with its error id while it is invalid. */
  describedBy(...hintIds: (string | undefined)[]): string | undefined;
}

/**
 * Read one field's validation state. Call during component initialisation;
 * the returned getters stay reactive.
 */
export function useWizardField(
  field: WizardFieldId,
  visibility: "after-attempt" | "immediate" = "after-attempt",
): WizardFieldState {
  const validation = getContext<ValidationContext | undefined>(
    CONTEXT_KEY,
  )?.validation;
  const issue = () =>
    validation && (validation.attempted || visibility === "immediate")
      ? validation.issues.find((entry) => entry.field === field)
      : undefined;
  const errorId = wizardFieldErrorId(field);
  return {
    get invalid() {
      return Boolean(issue());
    },
    get message() {
      return issue()?.message ?? "";
    },
    errorId,
    get retry() {
      return issue() ? validation?.retry?.[field] : undefined;
    },
    describedBy(...hintIds) {
      const ids = hintIds.filter((id): id is string => Boolean(id));
      if (issue()) ids.push(errorId);
      return ids.length > 0 ? ids.join(" ") : undefined;
    },
  };
}
