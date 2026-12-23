// File overview: View-only TypeScript types shared inside the React app, separate from API response
// types so navigation, toasts, and shell callbacks do not leak into backend contracts.

import type { ReactNode } from "react";
import type { Bootstrap, Mailbox, User } from "./types";
import type { NotificationScope, NotificationTopic, NotificationTopics } from "./lib/notificationTopics";

/** LocationState is the minimal browser URL state App passes through the manual router. */
export type LocationState = {
  path: string;
  search: string;
};

/** Toast is a transient global notification rendered by the root ToastStack. */
export type Toast = {
  id: number;
  kind: "loading" | "success" | "error";
  message: string;
  action?: {
    label: string;
    onClick: () => void;
  };
};

export type ToastCommitReason = "dismiss" | "timeout" | "background";

/** ToastUndo defers a mutation until its toast settles, giving the user a real cancellation window. */
export type ToastUndo = {
  label?: string;
  /** A notice has nothing to commit: its button is only an offer. Leaving the
   * app does not use it up, and its time starts again when the reader returns. */
  notice?: boolean;
  onUndo: () => void;
  onCommit: (reason: ToastCommitReason) => void;
};

/** MoveTarget identifies the destination mailbox for drag/drop message transfers. */
export type MoveTarget = {
  id: number;
  name: string;
};

export type MessageTransferAction = "move" | "copy";

/**
 * MailCategoryTarget is a category a drop can file mail into. It carries the
 * label alongside the stored name so a toast can say what the user aimed at
 * rather than the identifier behind it.
 */
export type MailCategoryTarget = {
  name: string;
  label: string;
};

export type UnlockedSecurityKey = {
  id: number;
  identity_id: number;
  label: string;
  fingerprint: string;
  public_key_armored: string;
  algorithm?: string;
  key_id?: string;
  encryption_key_id?: string;
  privateKey: unknown;
};

export type SecurityUnlockState = {
  unlockedUntil: number;
  keys: UnlockedSecurityKey[];
};

export type OpenSecurityUnlock = (identityID?: number, onUnlocked?: (state: SecurityUnlockState) => void, recipientKeyIDs?: string[], fallbackEmail?: string) => void;

/** DatePrefs is the subset of user preferences required by date-formatting helpers. */
export type DatePrefs = Pick<User, "date_locale" | "date_format">;

/** Navigate pushes a client-side URL without reloading the Go-served SPA. */
export type Navigate = (url: string) => void;
/** AddToast enqueues a global toast and returns its generated ID. */
export type AddToast = (message: string, kind?: Toast["kind"], undo?: ToastUndo) => number;
/** RefreshChrome reloads bootstrap/chrome state after mutations. */
export type RefreshChrome = () => Promise<Bootstrap | null>;

/** AppShellProps collects authenticated chrome state and shell callbacks shared across views. */
export type AppShellProps = {
  user: User;
  csrf: string;
  mailboxes: Mailbox[];
  latestSyncRun: import("./types").SyncRun | null;
  activeSyncRuns: import("./types").SyncRun[];
  /** The newest move that ended leaving messages behind, if there is one. */
  unfinishedMoveRun: import("./types").SyncRun | null;
  syncRunning: boolean;
  accountNeedsPassword: boolean;
  accountNotice: string;
  databaseUnavailable: boolean;
  enabledPlugins: string[];
  /** Pages enabled plugins contribute, listed under the sidebar's Organizer heading. */
  pluginViews: { path: string; label: string; icon: string }[];
  /** Sidebar category entries with the counts their lists hold. */
  mailCategories: import("./types").MailCategorySummary[];
  /** Messages still waiting to be read for their category headers. */
  mailCategoriesPending: number;
  /** Bumps when a sync stores messages, which is when a parcel can change. */
  mailGeneration: number;
  serverStartedAt: string;
  serverUptimeSeconds: number;
  buildVersion: string;
  buildDate: string;
  buildLabel: string;
  buildCommit: string;
  location: LocationState;
  navigate: Navigate;
  onMoveMessages: (messageIDs: number[], mailbox: MoveTarget, action?: MessageTransferAction) => void;
  onFileMessagesInCategory: (messageIDs: number[], category: MailCategoryTarget) => void;
  openCompose: (query?: string) => void;
  refreshChrome: RefreshChrome;
  notificationTopics: NotificationTopics;
  notificationScope: NotificationScope;
  setNotificationTopic: (topic: NotificationTopic, on: boolean) => Promise<void>;
  securityUnlockAvailable: boolean;
  securityUnlock: SecurityUnlockState;
  openSecurityUnlock: OpenSecurityUnlock;
  lockSecurity: () => void;
  logout: () => Promise<void>;
  children: ReactNode;
};
