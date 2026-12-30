import { fetchApi } from "./client";

export type AppWishState = "open" | "planned" | "available" | "declined";
export type AppWishReason =
  | "license"
  | "security"
  | "unmaintained"
  | "covered"
  | "effort";

/** An application the person would like kombify to offer. */
export interface AppWish {
  app_key: string;
  app_name: string;
  wished_at: string;
  state: AppWishState;
  reason: AppWishReason | null;
}

const PATH = "/api/v1/app-wishes";

export async function listAppWishes(): Promise<AppWish[]> {
  return (await fetchApi<{ wishes: AppWish[] }>(PATH)).data.wishes;
}

export async function wishForApp(
  name: string,
): Promise<{ app_key: string; app_name: string }> {
  return (
    await fetchApi<{ app_key: string; app_name: string }>(PATH, {
      method: "POST",
      body: JSON.stringify({ name }),
    })
  ).data;
}

export async function withdrawAppWish(appKey: string): Promise<void> {
  await fetchApi(`${PATH}/${encodeURIComponent(appKey)}`, { method: "DELETE" });
}
