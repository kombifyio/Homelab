/**
 * Small page state in the address, so signing in again or reloading returns to
 * it. The page itself does not navigate.
 */
import { replaceState } from "$app/navigation";
import { page } from "$app/state";

const current = () => new URL((page.shallow?.url ?? page.url).href);

export function addressParam(name: string): string | null {
  return current().searchParams.get(name);
}

export function keepInAddress(name: string, value: string): void {
  keepParamsInAddress({ [name]: value });
}

/** Updates several query parameters in one history entry so none overwrites another. */
export function keepParamsInAddress(entries: Record<string, string>): void {
  const url = current();
  let changed = false;
  for (const [name, value] of Object.entries(entries)) {
    if ((url.searchParams.get(name) ?? "") === value) continue;
    if (value) url.searchParams.set(name, value);
    else url.searchParams.delete(name);
    changed = true;
  }
  if (!changed) return;
  void replaceState(`${url.pathname}${url.search}${url.hash}`, page.state);
}
