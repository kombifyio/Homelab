import { redirect } from "@sveltejs/kit";
import { managedSetupGoals } from "#lib/wizard/builder-goals.js";
import { creationUseCaseHandoffKey } from "#lib/wizard/self-disclosure-handoff.js";
import type { PageLoad } from "./$types";
import {
  MANAGED_SETUP_CONTINUATION,
  MANAGED_SETUP_CREATION_HREF,
  NEW_SERVER_CREATION_HREF,
} from "#lib/server-links.js";

/**
 * Where kombify Cloud sends a person back after a plan checkout that started
 * from the managed server (`/setup?continue_intent=homelab-managed-setup`).
 * The creation opens on a new server and its Server step chooses the managed
 * one. Only the known continuation and catalog goal IDs are carried on.
 */
export const load: PageLoad = ({ url }) => {
  const intents = url.searchParams.getAll("continue_intent");
  const isManagedContinuation =
    intents.length === 1 && intents[0] === MANAGED_SETUP_CONTINUATION;
  const goals = managedSetupGoals(url.searchParams);
  const singleUseCase = creationUseCaseHandoffKey(url.searchParams);
  const target = new URL(
    isManagedContinuation
      ? MANAGED_SETUP_CREATION_HREF
      : NEW_SERVER_CREATION_HREF,
    url,
  );
  if (goals.length === 1) target.searchParams.set("use-case", goals[0]!);
  else if (goals.length > 1)
    target.searchParams.set("managed_goals", goals.join(","));
  else if (singleUseCase) target.searchParams.set("use-case", singleUseCase);
  throw redirect(307, target.pathname + target.search);
};
