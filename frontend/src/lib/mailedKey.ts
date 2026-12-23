// File overview: Saving a PGP public key that arrived in a mail.

import type { ThreadSecurityRuntimePlugin } from "../plugins/threadSecurity";
import type { ContactPGPKey } from "../types";

type KeyStore = Pick<ThreadSecurityRuntimePlugin, "publicKeys" | "resolveContactPGPKeyImport" | "savePublicKey">;

/**
 * saveMailedKey is the one way a key that came in a mail is saved. The saved key
 * becomes the one that is used, so what is stored is read again right before,
 * whatever the button said, and replacing a key is asked about. A key store that
 * cannot be read is an error, never an empty one.
 */
export async function saveMailedKey(
  store: KeyStore,
  csrf: string,
  email: string,
  key: ContactPGPKey,
  confirmReplace: (question: string) => boolean
): Promise<"imported" | "same" | "different"> {
  const saved = await store.publicKeys([email], true);
  const { status } = store.resolveContactPGPKeyImport(saved.keys || [], key);
  if (status === "same") return "same";
  if (status === "different" && !confirmReplace(`A different PGP public key is already saved for ${email}. Use this one instead? Compare it with the sender first: anybody can put a key into a mail.`)) {
    return "different";
  }
  await store.savePublicKey(csrf, { ...key, email, is_preferred: true });
  return "imported";
}
