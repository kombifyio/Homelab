/**
 * Creation drafts (KOMBIFY-DESIGN-SYSTEM-STANDARD.md §9): where the signed-in
 * owner stands in one creation process, kept by Homelab so every frame and
 * device continues it. The server refuses any field that carries a secret.
 */
import { fetchApi } from "./client";
import {
  creationPath,
  creationReadPath,
  recheckPageAccount,
} from "#lib/auth/account-change.svelte.js";

export type CreationDraftStep =
  "goals" | "server" | "access" | "users" | "login";

export interface CreationDraftRecord {
  key: string;
  process: string;
  step: CreationDraftStep;
  furthest: CreationDraftStep;
  answers: Record<string, unknown>;
  expires_at: string;
  updated_at: string;
}

export interface CreationDraftWrite {
  // adopt-existing compares the exact last read. Empty creates once.
  expected_updated_at?: string;
  process: string;
  step: CreationDraftStep;
  furthest: CreationDraftStep;
  answers: Record<string, unknown>;
}

const draftPath = (key: string) =>
  `/api/v1/creation/drafts/${encodeURIComponent(key)}`;

export async function getCreationDraft(
  key: string,
): Promise<CreationDraftRecord | null> {
  const res = await fetchApi<{ draft: CreationDraftRecord | null }>(
    await creationReadPath(draftPath(key)),
  );
  await recheckPageAccount();
  // The endpoint explicitly returns { draft: null } for an empty slot.
  // An incomplete response must never let autosave replace an existing draft.
  if (res.data?.draft === undefined)
    throw new Error("creation_draft_unreadable");
  return res.data.draft;
}

export async function putCreationDraft(
  key: string,
  draft: CreationDraftWrite,
  signal?: AbortSignal,
): Promise<CreationDraftRecord | null> {
  // Another tab can replace the session without signing this page out.
  // Never replay these answers after renewal under a different account.
  await recheckPageAccount("decision");
  const res = await fetchApi<{ draft: CreationDraftRecord | null }>(
    creationPath(draftPath(key)),
    { method: "PUT", body: JSON.stringify(draft), signal, once: true },
  );
  return res.data?.draft ?? null;
}

export async function discardCreationDraft(
  key: string,
  signal?: AbortSignal,
  expectedUpdatedAt?: string,
): Promise<void> {
  const path = draftPath(key);
  const target =
    expectedUpdatedAt === undefined
      ? path
      : `${path}?expected_updated_at=${encodeURIComponent(expectedUpdatedAt)}`;
  await recheckPageAccount("decision");
  await fetchApi<{ draft: null }>(creationPath(target), {
    method: "DELETE",
    signal,
    once: true,
  });
}
