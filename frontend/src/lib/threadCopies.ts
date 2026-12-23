import type { ThreadMessage } from "../types";

/**
 * A drawn message can stand for more rows than its own: the server hides the
 * second copy of a mail - Gmail's All Mail, the sender's Sent folder - behind the
 * one it draws and names them in copy_ids and folder_copy_ids. These helpers are
 * what the thread view asks instead of comparing message ids itself.
 */
type DrawnMessage = Pick<ThreadMessage, "copy_ids" | "folder_copy_ids"> & { message: Pick<ThreadMessage["message"], "id"> };

/**
 * openedThreadMessage finds the drawn message for the row a thread was opened
 * by. That row may be a hidden copy, and then it is the message drawn in its
 * place. Undefined means the thread does not hold the row at all.
 */
export function openedThreadMessage<T extends DrawnMessage>(thread: T[], messageID: number): T | undefined {
  return thread.find((item) => item.message.id === messageID)
    ?? thread.find((item) => item.copy_ids?.includes(messageID));
}

/**
 * folderMessageIDs lists the rows a move of the given drawn messages has to name:
 * every copy that sits in the drawn row's own folder. A copy in another folder
 * stays where it is.
 */
export function folderMessageIDs<T extends DrawnMessage>(items: T[]): number[] {
  return [...new Set(items.flatMap((item) => item.folder_copy_ids ?? [item.message.id]))];
}
