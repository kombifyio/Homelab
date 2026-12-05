/**
 * Wallet item ids (`itm_` plus 26 base32 characters). Kept apart from
 * `item-types.ts` so the app shell can recognise an id (the denial prompt)
 * without loading the item editor and the SSH CA code behind it.
 */
export const WALLET_ITEM_ID = /^itm_[a-z2-7]{26}$/;
