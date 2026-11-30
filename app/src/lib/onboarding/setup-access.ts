/**
 * The access answer of the first-run setup, kept until the first founding run
 * (process `stack`) uses it.
 *
 * Why a creation draft: the answer has to outlive the page, the tab and the
 * device the setup ran on, and belong to the signed-in owner, exactly like
 * the wizard's own answers. Homelab already keeps those per owner on the
 * server (`/api/v1/creation/drafts/{key}`, pkg/controlplane creation_draft.go),
 * with a closed contract that refuses secrets; an access mode and a base
 * domain fit it as they are. It lives under its own key, not inside the
 * wizard's `stack-create` draft, so it never reopens a step or announces a
 * restored draft, and the wizard's own draft ending (an accepted run, "leave")
 * does not take it along. Browser storage would lose it on another device; no
 * other durable per-owner record exists for it.
 *
 * Like every draft it expires seven days after its last write. A missing or
 * expired answer only means the Access step is asked again.
 */
import {
  discardCreationDraft,
  getCreationDraft,
  putCreationDraft,
} from "#lib/api/creationDrafts.js";
import type { AccessModeValue } from "#lib/wizard/index.js";

export const SETUP_ACCESS_DRAFT_KEY = "setup-access";

export interface SetupAccessAnswer {
  mode: AccessModeValue;
  /** The base domain entered on the Access step; empty for an automatic address. */
  domainBase: string;
}

function parse(value: unknown): SetupAccessAnswer | null {
  if (typeof value !== "object" || value === null) return null;
  const answer = (value as { setupAccess?: unknown }).setupAccess;
  if (typeof answer !== "object" || answer === null) return null;
  const { mode, domainBase } = answer as Record<string, unknown>;
  if (mode !== "home" && mode !== "anywhere") return null;
  return {
    mode,
    domainBase: typeof domainBase === "string" ? domainBase.trim() : "",
  };
}

/** The kept answer, or null when there is none or it cannot be read. */
export async function loadSetupAccess(): Promise<SetupAccessAnswer | null> {
  try {
    const draft = await getCreationDraft(SETUP_ACCESS_DRAFT_KEY);
    return draft ? parse(draft.answers) : null;
  } catch {
    return null;
  }
}

/** Keeps the answer for the first founding run; throws when it cannot. */
export async function saveSetupAccess(
  answer: SetupAccessAnswer,
): Promise<void> {
  await putCreationDraft(SETUP_ACCESS_DRAFT_KEY, {
    process: "stack",
    step: "access",
    furthest: "access",
    answers: {
      setupAccess: {
        mode: answer.mode,
        domainBase: answer.domainBase.trim(),
      },
    },
  });
}

/** Ends the answer once the founding run it was kept for was accepted. */
export function clearSetupAccess(): Promise<void> {
  return discardCreationDraft(SETUP_ACCESS_DRAFT_KEY).catch(() => undefined);
}
