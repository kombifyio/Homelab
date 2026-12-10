/**
 * Item value policy (Gateway `services/wallet-store/AGENT-ACCESS.md`, "Item
 * policy and use targets"): who may receive an item's value. The Wallet Store
 * stays the authority; the editor only offers what the contract allows.
 */

/** `read_right_holders`: holders of the read right may receive the value.
 * `use_only`: nobody receives it, the owner included; it can only be used. */
export const VALUE_ACCESS = ["read_right_holders", "use_only"] as const;
export type ValueAccess = (typeof VALUE_ACCESS)[number];
export const DEFAULT_VALUE_ACCESS: ValueAccess = "read_right_holders";

export interface ItemPolicy {
  valueAccess: ValueAccess;
}
