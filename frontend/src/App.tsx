// File overview: Root React coordinator for bootstrap, session routing, global chrome state,
// toast lifecycle, server-sent events, browser-history navigation, and the compose overlay.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ApiError, api } from "./api";
import { notifyChromeEvent } from "./chromeEvents";
import type { Bootstrap, ChromeEvent, FrontendPluginDefinition, SyncRun, ThemeDefinition } from "./types";
import type { LocationState, MailCategoryTarget, MessageTransferAction, MoveTarget, SecurityUnlockState, Toast, ToastCommitReason, ToastUndo } from "./appTypes";
import { ToastStack } from "./components/common";
import { LogoMark } from "./components/Icon";
import { SetupPage, LoginPage, PasswordResetPage } from "./features/auth/AuthPages";
import { AppShell } from "./features/layout/AppShell";
import { ComposeOverlay } from "./features/compose/ComposeViews";
import { RouteView } from "./RouteView";
import { whenSafeToReload } from "./lib/deliver";
import { messageFromError } from "./lib/errors";
import { recordFiledMessages, releaseFiledMessages } from "./lib/filedMessages";
import { messageCountLabel } from "./lib/format";
import { loadMailSortOrder } from "./lib/mailSort";
import { currentLocation, defaultMailURL, mailRoute, mailViewCategory, messageURL } from "./lib/routes";
import { keepSignInLanding, takeSignInLanding } from "./lib/signInLanding";
import { cancelScrollRestore, locationKey, rememberScroll, rememberScrollLeaving, rememberedScroll, restoreScroll, scrollAfterNavigation } from "./lib/scrollMemory";
import { appIconURL, syncDocumentIcon, syncDocumentManifest } from "./lib/appIcon";
import {
  androidNativeAvailable,
  androidNotificationTopics,
  androidPushSubscription,
  registerAndroidPush,
  setAndroidNotificationTopics,
  unregisterAndroidPush,
  type AndroidNotificationTopics
} from "./lib/androidNative";
import { serverBuildIdentity, serverShellDiffers } from "./lib/shellFreshness";
import { applyDocumentTheme, syncBrowserChromeColor, systemThemeID, watchSystemThemePreference } from "./lib/theme";
import { embeddedBootstrap } from "./lib/startup";
import { appViews, emptyRuntimePlugins, loadRuntimePlugins, type RuntimePlugins } from "./plugins/runtime";
import { emptySecurityUnlockState, securityUnlockPlugin } from "./plugins/securityUnlock";
import { useCalendarOutboxFlush } from "./features/calendar/useCalendarOutboxFlush";
import { useMailOutboxFlush } from "./features/compose/useMailOutboxFlush";
import { reminderBody } from "./lib/calendarReminders";
import {
  anyNotificationTopic,
  noNotificationTopics,
  parseNotificationTopics,
  serializeNotificationTopics,
  withNotificationTopic,
  type NotificationScope,
  type NotificationTopic,
  type NotificationTopics
} from "./lib/notificationTopics";
import { defaultSwipePreferences } from "./lib/swipeActions";


// Push notifications should identify the human sender when possible. This helper
// strips RFC5322 angle-address syntax and falls back to the email local part.
function displayNotificationSender(raw: string) {
  const trimmed = raw.trim();
  if (!trimmed) return "";
  const angle = trimmed.match(/^(.+?)\s*<[^>]+>$/);
  const value = (angle ? angle[1] : trimmed).replace(/^"|"$/g, "").trim();
  if (!value.includes("@")) return truncateNotificationText(value, 64);
  return truncateNotificationText(value.split("@")[0] || value, 64);
}

function truncateNotificationText(value: string, max: number) {
  const trimmed = value.trim().replace(/\s+/g, " ");
  if (trimmed.length <= max) return trimmed;
  return `${trimmed.slice(0, Math.max(0, max - 1)).trimEnd()}...`;
}

const allMailWakePrefetchAfterMS = 3 * 60 * 1000;
const notificationPreferenceKey = "rolltop.notifications.enabled";
const notificationTopicsKey = "rolltop.notifications.topics";
const pushSubscriptionOwnerKey = "rolltop.push.owner-user-id";
const pluginThemeLinkID = "rolltop-plugin-theme-css";
const notificationIconURL = appIconURL("mail");
const calendarNotificationIconURL = appIconURL("calendar");
const notificationBadgeURL = "/icon.svg?v=transparent-logo-v2";
const toastDurationMS = 4200;
const undoToastDurationMS = 6000;
// How long adopting a new build waits for moves that are being sent again.
const freshShellDeliveryWaitMS = 15 * 1000;
let inMemoryPushSubscriptionOwner = 0;

function themeChoices(themes: ThemeDefinition[] | undefined): ThemeDefinition[] {
  return themes && themes.length > 0 ? themes : [
    { id: systemThemeID, name: "System" },
    { id: "classic", name: "Classic" },
    { id: "classic_dark", name: "Classic Dark" }
  ];
}

function loadPluginThemeCSS(theme: ThemeDefinition | undefined) {
  let link = document.getElementById(pluginThemeLinkID) as HTMLLinkElement | null;
  const href = theme?.css_url || "";
  if (!href) {
    link?.remove();
    return;
  }
  if (!link) {
    link = document.createElement("link");
    link.id = pluginThemeLinkID;
    link.rel = "stylesheet";
    document.head.appendChild(link);
  }
  if (link.href !== new URL(href, window.location.href).href) {
    // A plugin theme brings its own --chrome, so the browser chrome can only be
    // right once this stylesheet has actually applied. Reading the token before
    // then yields the previous theme's colour and never corrects itself.
    link.onload = () => syncBrowserChromeColor();
    link.href = href;
  }
}

type SecurityUnlockWorkerMessage = {
  type: "rolltop:security-unlock-get" | "rolltop:security-unlock-set";
  userID: number;
  state?: unknown;
};

function postServiceWorkerMessage(message: SecurityUnlockWorkerMessage) {
  if (!("serviceWorker" in navigator)) return;
  const controller = navigator.serviceWorker.controller;
  if (controller) {
    controller.postMessage(message);
    return;
  }
  navigator.serviceWorker.ready
    .then((registration) => registration.active?.postMessage(message))
    .catch(() => {
      // The tab-level unlock state still works without the service worker.
    });
}

async function publishSecurityUnlockToWorker(userID: number, state: SecurityUnlockState, runtimePlugins: RuntimePlugins) {
  const plugin = securityUnlockPlugin(runtimePlugins.all);
  if (!plugin) return;
  const serialized = await plugin.serializeUnlockState(state);
  postServiceWorkerMessage({ type: "rolltop:security-unlock-set", userID, state: serialized });
}

function requestSecurityUnlockFromWorker(userID: number) {
  postServiceWorkerMessage({ type: "rolltop:security-unlock-get", userID });
}

function storedNotificationTopics(): NotificationTopics {
  try {
    return parseNotificationTopics(window.localStorage.getItem(notificationTopicsKey), window.localStorage.getItem(notificationPreferenceKey));
  } catch {
    return parseNotificationTopics(null, null);
  }
}

// The single switch's key is kept in step so a page from before the choice
// existed still reads "off" for a browser told about nothing.
function storeNotificationTopics(topics: NotificationTopics) {
  try {
    window.localStorage.setItem(notificationTopicsKey, serializeNotificationTopics(topics));
    window.localStorage.setItem(notificationPreferenceKey, anyNotificationTopic(topics) ? "on" : "off");
  } catch {
    // Ignore unavailable browser storage; in-memory state still controls this tab.
  }
}

function initialNotificationTopics(): NotificationTopics {
  if (!("Notification" in window) || Notification.permission !== "granted") return noNotificationTopics;
  return storedNotificationTopics();
}

function webPushSupported() {
  return "Notification" in window && "serviceWorker" in navigator && "PushManager" in window && window.isSecureContext;
}

function pushSubscriptionOwner() {
  try {
    const value = Number(window.localStorage.getItem(pushSubscriptionOwnerKey));
    return Number.isSafeInteger(value) && value > 0 ? value : inMemoryPushSubscriptionOwner;
  } catch {
    return inMemoryPushSubscriptionOwner;
  }
}

function setPushSubscriptionOwner(userID: number | null) {
  inMemoryPushSubscriptionOwner = userID && userID > 0 ? userID : 0;
  try {
    if (userID && userID > 0) window.localStorage.setItem(pushSubscriptionOwnerKey, String(userID));
    else window.localStorage.removeItem(pushSubscriptionOwnerKey);
  } catch {
    // Endpoint rotation still works for this session when storage is unavailable.
  }
}

function urlBase64ToUint8Array(value: string) {
  const padding = "=".repeat((4 - (value.length % 4)) % 4);
  const base64 = (value + padding).replace(/-/g, "+").replace(/_/g, "/");
  const raw = window.atob(base64);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i += 1) out[i] = raw.charCodeAt(i);
  return out;
}

async function pushServiceWorkerRegistration() {
  if (!("serviceWorker" in navigator)) throw new Error("Service workers are not supported.");
  const existing = await navigator.serviceWorker.getRegistration("/");
  const registration = existing || (await navigator.serviceWorker.register("/sw.js"));
  void registration.update().catch(() => undefined);
  return navigator.serviceWorker.ready;
}

async function subscribeWebPush(csrf: string, userID: number, topics: NotificationTopics) {
  const [{ public_key: publicKey }, registration] = await Promise.all([
    api.pushVAPIDPublicKey(),
    pushServiceWorkerRegistration()
  ]);
  let subscription = await registration.pushManager.getSubscription();
  if (subscription && pushSubscriptionOwner() !== userID) {
    await subscription.unsubscribe();
    subscription = await registration.pushManager.getSubscription();
    if (subscription) throw new Error("Could not rotate the prior account's push subscription.");
  }
  if (!subscription) {
    subscription = await registration.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(publicKey)
    });
  }
  // The topics travel with every save: the server decides from them what a
  // push to this endpoint may carry.
  await api.savePushSubscription(csrf, { ...subscription.toJSON(), topics });
  setPushSubscriptionOwner(userID);
}

async function unsubscribeWebPush(csrf: string) {
  if (!("serviceWorker" in navigator)) return;
  const registration = await navigator.serviceWorker.getRegistration("/");
  const subscription = await registration?.pushManager.getSubscription();
  if (!subscription) return;
  await api.deletePushSubscription(csrf, subscription.endpoint).catch(() => undefined);
  await subscription.unsubscribe();
  setPushSubscriptionOwner(null);
}

/**
 * App owns process-wide browser state: bootstrap/session data, current URL,
 * top-level toasts, SSE chrome refreshes, optimistic message hiding, and the
 * compose overlay. Feature views stay below RouteView so they can be remounted
 * by URL changes without taking the shell state with them.
 */
/** endSession ends this browser's session on the server. A refused token is an
 * answer too: the session this page belongs to is gone, ended in another tab. */
async function endSession(csrf: string): Promise<void> {
  try {
    await api.logout(csrf);
  } catch (err) {
    if (!(err instanceof ApiError && err.status === 403)) throw err;
  }
}

export default function App() {
  const [location, setLocation] = useState<LocationState>(() => currentLocation());
  const [bootstrap, setBootstrap] = useState<Bootstrap | null>(() => {
    const initial = embeddedBootstrap();
    if (initial) api.retainMailCacheForUser(initial.user?.id || 0);
    return initial;
  });
  const [runtimePlugins, setRuntimePlugins] = useState<RuntimePlugins>(() => emptyRuntimePlugins());
  const [bootError, setBootError] = useState("");
  const [toasts, setToasts] = useState<Toast[]>([]);
  // The last sign-out did not reach the server.
  const [sessionLeftOpen, setSessionLeftOpen] = useState(false);
  const [hiddenMessageIDs, setHiddenMessageIDs] = useState<Set<number>>(() => new Set());
  const [composeOverlayQuery, setComposeOverlayQuery] = useState<string | null>(null);
  const toastSeq = useRef(1);
  const toastTimers = useRef<Map<number, number>>(new Map());
  const pendingToastUndos = useRef<Map<number, ToastUndo>>(new Map());
  const lastNotify = useRef<{ id: number; stored: number } | null>(null);
  const lastMouseActivityAt = useRef(Date.now());
  const lastAllMailWakePrefetchAt = useRef(0);
  const [notificationTopics, setNotificationTopics] = useState(initialNotificationTopics);
  const notificationsEnabled = anyNotificationTopic(notificationTopics);
  // The resubscribe on load reads the topics through a ref, so a switch that
  // leaves the browser notified of something does not run it a second time
  // beside the save the switch already made.
  const notificationTopicsRef = useRef(notificationTopics);
  notificationTopicsRef.current = notificationTopics;
  // Inside the Android app the switches are the app's: it shows the
  // notifications, and the page (a WebView without push) shows none.
  const [androidNotifications, setAndroidNotifications] = useState<AndroidNotificationTopics | null>(null);
  const androidNotificationsRef = useRef(androidNotifications);
  androidNotificationsRef.current = androidNotifications;
  const insideAndroidApp = androidNativeAvailable();
  const notificationScope: NotificationScope = !insideAndroidApp
    ? "browser"
    : !androidNotifications?.available
      ? "none"
      : androidNotifications.allowed ? "device" : "device-blocked";
  const shownNotificationTopics: NotificationTopics = !insideAndroidApp
    ? notificationTopics
    : androidNotifications?.available
      ? { mail: androidNotifications.mail, calendar: androidNotifications.calendar }
      : noNotificationTopics;
  const [securityUnlock, setSecurityUnlock] = useState<SecurityUnlockState>({ unlockedUntil: 0, keys: [] });
  const [securityUnlockOpen, setSecurityUnlockOpen] = useState(false);
  const [securityUnlockIdentityID, setSecurityUnlockIdentityID] = useState<number | null>(null);
  const [securityUnlockRecipientKeyIDs, setSecurityUnlockRecipientKeyIDs] = useState<string[]>([]);
  const [securityUnlockFallbackEmail, setSecurityUnlockFallbackEmail] = useState("");
  const securityUnlockCallbackRef = useRef<((state: SecurityUnlockState) => void) | null>(null);
  const securityUnlockRef = useRef<SecurityUnlockState>(emptySecurityUnlockState);
  const activeUserIDRef = useRef<number | null>(null);
  const runtimePluginsRef = useRef<RuntimePlugins>(emptyRuntimePlugins());
  const runtimePluginDefinitions = bootstrap?.frontend_plugins || [];
  const runtimePluginDefinitionsSignature = JSON.stringify(runtimePluginDefinitions);
  const runtimePluginsReadyToLoad = bootstrap !== null;
  const runtimePluginDefinitionsRef = useRef<readonly FrontendPluginDefinition[]>(runtimePluginDefinitions);
  runtimePluginDefinitionsRef.current = runtimePluginDefinitions;
  const runtimePluginLoadGenerationRef = useRef(0);
  const bootstrappedFromHTMLRef = useRef(bootstrap !== null);
  const bootstrapGenerationRef = useRef(0);
  const unauthorizedRefreshRef = useRef(false);
  const loadedBuildIdentityRef = useRef("");
  const shellCheckRunningRef = useRef(false);
  const shellReloadingRef = useRef(false);

  const reloadForFreshShell = useCallback(() => {
    if (shellReloadingRef.current) return;
    shellReloadingRef.current = true;
    // Returning to the app is both when a new build is noticed and when moves
    // the phone interrupted are sent again; reloading first would drop them.
    // A reader who has started something in the meantime keeps it: the next
    // return to the app notices the new build again.
    void whenSafeToReload(freshShellDeliveryWaitMS).then((safe) => {
      if (safe) window.location.reload();
      else shellReloadingRef.current = false;
    });
  }, []);

  // Navigation is intentionally tiny and local: Go serves every SPA route, so
  // the client only needs to update history and reparse LocationState.
  // The route on screen as far as scroll memory is concerned. Every navigation
  // sets it the moment it changes the URL, not when React next renders, so a
  // second step taken before that render remembers the right route.
  const shownLocationKeyRef = useRef(locationKey(location));
  const lastScrollYRef = useRef(0);

  const replaceRoute = useCallback((url: string) => {
    window.history.replaceState({}, "", url);
    const to = currentLocation();
    shownLocationKeyRef.current = locationKey(to);
    setLocation(to);
  }, []);

  const navigate = useCallback((url: string) => {
    const from = currentLocation();
    const leftAt = window.scrollY;
    window.history.pushState({}, "", url);
    const to = currentLocation();
    rememberScrollLeaving(from, to, leftAt);
    shownLocationKeyRef.current = locationKey(to);
    setLocation(to);
    const scrollTo = scrollAfterNavigation(from, to);
    // A restore still running for the page being left must not go on to
    // scroll the next one once it has loaded.
    if (scrollTo !== null) restoreScroll(scrollTo);
    else cancelScrollRestore();
  }, []);

  // The tab icon names the area on screen, so a calendar window and a mail
  // window stay distinguishable in the tab strip and the window switcher; the
  // manifest link makes "Install" on a calendar page install the calendar app.
  useEffect(() => {
    syncDocumentIcon(location.path);
    syncDocumentManifest(location.path);
  }, [location.path]);

  // A history step is the browser's to restore, and it does - but only as far
  // as the page reaches at that moment, and a list that is still loading is
  // short. Where this session remembers the position, it is restored again
  // once the list is tall enough. The page being left is still drawn when the
  // event fires, so its own offset is still the one to remember.
  // The offset is the last one a scroll event reported rather than
  // `window.scrollY` at the event: a browser may already have restored the
  // entry it is stepping to by the time popstate fires, while the scroll event
  // that restoration causes is only dispatched on the next frame.
  useEffect(() => {
    lastScrollYRef.current = window.scrollY;
    const onScroll = () => {
      lastScrollYRef.current = window.scrollY;
    };
    const onPop = () => {
      rememberScroll(shownLocationKeyRef.current, lastScrollYRef.current);
      const to = currentLocation();
      shownLocationKeyRef.current = locationKey(to);
      setLocation(to);
      const remembered = rememberedScroll(locationKey(to));
      if (remembered !== undefined) restoreScroll(remembered);
      else cancelScrollRestore();
    };
    window.addEventListener("scroll", onScroll, { passive: true });
    window.addEventListener("popstate", onPop);
    return () => {
      window.removeEventListener("scroll", onScroll);
      window.removeEventListener("popstate", onPop);
    };
  }, []);

  // Bootstrap is the shared chrome contract: auth state, CSRF token, folder
  // counts, active sync runs, enabled plugins, and account warnings.
  const refreshBootstrap = useCallback(async () => {
    const generation = bootstrapGenerationRef.current;
    try {
      const data = await api.bootstrap();
      if (generation !== bootstrapGenerationRef.current) return null;
      api.retainMailCacheForUser(data.user?.id || 0);
      setBootstrap(data);
      setBootError("");
      return data;
    } catch (err) {
      if (generation !== bootstrapGenerationRef.current) return null;
      setBootError(messageFromError(err));
      return null;
    }
  }, []);

  useEffect(() => {
    if (!bootstrappedFromHTMLRef.current) void refreshBootstrap();
  }, [refreshBootstrap]);

  // A 401 on any authenticated request means the server no longer accepts this
  // session. Re-run bootstrap so the app learns it is signed out and the routing
  // effect sends it to /login, instead of leaving the expired session stranded
  // behind a generic error toast on whatever call happened to notice. Guarded on
  // a signed-in user so the 401 a failed sign-in attempt returns — which
  // LoginView surfaces itself — does not kick off a bootstrap here.
  useEffect(() => {
    api.setUnauthorizedHandler(() => {
      if (!bootstrap?.user) return;
      // Several requests can 401 at once when the session expires; coalesce them
      // into a single bootstrap refresh instead of firing one per response. The
      // guard clears when the refresh settles, by which point bootstrap.user is
      // gone and the check above absorbs any stragglers.
      if (unauthorizedRefreshRef.current) return;
      unauthorizedRefreshRef.current = true;
      void refreshBootstrap().finally(() => {
        unauthorizedRefreshRef.current = false;
      });
    });
    return () => api.setUnauthorizedHandler(null);
  }, [bootstrap?.user, refreshBootstrap]);

  // A browser or Android wrapper can keep a SPA document alive across server
  // deployments. Check only after a real background/foreground transition and
  // adopt a newly deployed bundle when its hashed shell assets change.
  useEffect(() => {
    let cancelled = false;
    let observedHidden = document.visibilityState === "hidden";
    async function checkShell() {
      if (document.visibilityState !== "visible" || shellCheckRunningRef.current || shellReloadingRef.current) return;
      shellCheckRunningRef.current = true;
      try {
        const differs = await serverShellDiffers();
        if (!cancelled && differs) reloadForFreshShell();
      } finally {
        shellCheckRunningRef.current = false;
      }
    }
    function onVisibilityChange() {
      if (document.visibilityState === "hidden") {
        observedHidden = true;
      } else if (observedHidden) {
        void checkShell();
      }
    }
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      cancelled = true;
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [reloadForFreshShell]);

  useEffect(() => {
    const identity = serverBuildIdentity(bootstrap);
    if (!identity) return;
    if (!loadedBuildIdentityRef.current) {
      loadedBuildIdentityRef.current = identity;
      return;
    }
    if (androidNativeAvailable() && loadedBuildIdentityRef.current !== identity) reloadForFreshShell();
  }, [bootstrap?.build_version, bootstrap?.build_date, bootstrap?.build_label, bootstrap?.build_commit, reloadForFreshShell]);

  useEffect(() => {
    const savedTheme = bootstrap?.user?.theme;
    const choices = themeChoices(bootstrap?.available_themes);
    // Falling back to Classic here would override the unmarked shell the server
    // sends for the System theme, which is a flip to light on a dark desktop —
    // and on the signed-out shells there is no stored theme at all.
    const selected = choices.find((choice) => choice.id === savedTheme) || choices.find((choice) => choice.id === systemThemeID);
    loadPluginThemeCSS(selected);
    applyDocumentTheme(selected?.id || systemThemeID);
  }, [bootstrap?.user?.theme, bootstrap?.available_themes]);

  useEffect(() => watchSystemThemePreference(), []);

  useEffect(() => {
    const userID = bootstrap?.user?.id || null;
    if (activeUserIDRef.current === userID) return;
    const previousUserID = activeUserIDRef.current;
    activeUserIDRef.current = userID;
    securityUnlockRef.current = emptySecurityUnlockState;
    setSecurityUnlock(emptySecurityUnlockState);
    setSecurityUnlockOpen(false);
    setSecurityUnlockIdentityID(null);
    setSecurityUnlockRecipientKeyIDs([]);
    setSecurityUnlockFallbackEmail("");
    securityUnlockCallbackRef.current = null;
    if (previousUserID) void publishSecurityUnlockToWorker(previousUserID, emptySecurityUnlockState, runtimePluginsRef.current);
    if (userID) requestSecurityUnlockFromWorker(userID);
  }, [bootstrap?.user?.id]);

  // Once bootstrap is known, normalize the unauthenticated/authenticated routes
  // so setup/login/mail all share one source of truth.
  useEffect(() => {
    if (!bootstrap) return;
    if (!bootstrap.users_exist && location.path !== "/setup") {
      replaceRoute("/setup");
      return;
    }
    if (bootstrap.users_exist && !bootstrap.user && location.path !== "/login" && location.path !== "/reset-password") {
      keepSignInLanding(currentLocation());
      replaceRoute("/login");
      return;
    }
    if (!bootstrap.user) return;
    setSessionLeftOpen(false);
    // Whatever page signing in ended on, a file the app handed over goes first.
    const landing = takeSignInLanding();
    if (landing) {
      replaceRoute(landing);
      return;
    }
    const { path } = currentLocation();
    if (path === "/" || path === "/login" || path === "/setup" || path === "/reset-password") {
      replaceRoute(defaultMailURL);
    }
  }, [bootstrap, location.path, replaceRoute]);

  const clearToast = useCallback((id: number) => {
    const timer = toastTimers.current.get(id);
    if (timer !== undefined) window.clearTimeout(timer);
    toastTimers.current.delete(id);
    setToasts((items) => items.filter((toast) => toast.id !== id));
  }, []);

  const settleToast = useCallback((id: number, reason: ToastCommitReason) => {
    const pending = pendingToastUndos.current.get(id);
    pendingToastUndos.current.delete(id);
    clearToast(id);
    pending?.onCommit(reason);
  }, [clearToast]);

  const removeToast = useCallback((id: number) => {
    settleToast(id, "dismiss");
  }, [settleToast]);

  const addToast = useCallback(
    (message: string, kind: Toast["kind"] = "success", undo?: ToastUndo) => {
      const id = toastSeq.current++;
      if (undo && kind !== "loading") pendingToastUndos.current.set(id, undo);
      const action = undo && kind !== "loading" ? {
        label: undo.label || "Undo",
        onClick: () => {
          const pending = pendingToastUndos.current.get(id);
          if (!pending) return;
          pendingToastUndos.current.delete(id);
          clearToast(id);
          pending.onUndo();
        }
      } : undefined;
      setToasts((items) => [...items, { id, kind, message, action }]);
      if (kind !== "loading") {
        const duration = undo ? undoToastDurationMS : toastDurationMS;
        toastTimers.current.set(id, window.setTimeout(() => settleToast(id, "timeout"), duration));
      }
      return id;
    },
    [clearToast, settleToast]
  );

  const updateToast = useCallback(
    (id: number, message: string, kind: Toast["kind"]) => {
      setToasts((items) => items.map((toast) => (toast.id === id ? { ...toast, message, kind } : toast)));
      if (kind !== "loading") {
        const timer = toastTimers.current.get(id);
        if (timer !== undefined) window.clearTimeout(timer);
        toastTimers.current.set(id, window.setTimeout(() => settleToast(id, "timeout"), toastDurationMS));
      }
    },
    [settleToast]
  );

  useEffect(() => {
    function flushDeferredToasts() {
      Array.from(pendingToastUndos.current.entries()).forEach(([id, undo]) => {
        if (undo.notice) window.clearTimeout(toastTimers.current.get(id));
        else settleToast(id, "background");
      });
    }
    function removeStaleDeferredToasts() {
      pendingToastUndos.current.forEach((undo, id) => {
        if (!undo.notice) return;
        window.clearTimeout(toastTimers.current.get(id));
        toastTimers.current.set(id, window.setTimeout(() => settleToast(id, "timeout"), undoToastDurationMS));
      });
      setToasts((items) => items.filter((toast) => !toast.action || pendingToastUndos.current.has(toast.id)));
    }
    function onVisibilityChange() {
      if (document.visibilityState === "hidden") flushDeferredToasts();
      else removeStaleDeferredToasts();
    }
    window.addEventListener("pagehide", flushDeferredToasts);
    window.addEventListener("pageshow", removeStaleDeferredToasts);
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      window.removeEventListener("pagehide", flushDeferredToasts);
      window.removeEventListener("pageshow", removeStaleDeferredToasts);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [settleToast]);

  const reloadRuntimePlugins = useCallback(async () => {
    const generation = ++runtimePluginLoadGenerationRef.current;
    setRuntimePlugins((current) => ({ ...current, status: "loading", errors: [] }));
    try {
      const plugins = await loadRuntimePlugins(runtimePluginDefinitionsRef.current);
      if (generation !== runtimePluginLoadGenerationRef.current) return;
      runtimePluginsRef.current = plugins;
      setRuntimePlugins(plugins);
    } catch (err) {
      if (generation !== runtimePluginLoadGenerationRef.current) return;
      const message = messageFromError(err);
      const failed: RuntimePlugins = {
        ...runtimePluginsRef.current,
        status: "ready",
        errors: [{ id: "runtime", name: "Plugin runtime", message }]
      };
      runtimePluginsRef.current = failed;
      setRuntimePlugins(failed);
      addToast(message, "error");
    }
  }, [addToast, runtimePluginDefinitionsSignature]);

  useEffect(() => {
    if (!runtimePluginsReadyToLoad) return;
    void reloadRuntimePlugins();
    return () => {
      runtimePluginLoadGenerationRef.current += 1;
    };
  }, [reloadRuntimePlugins, runtimePluginsReadyToLoad]);

  const applySecurityUnlock = useCallback((state: SecurityUnlockState, broadcast = false) => {
    securityUnlockRef.current = state;
    setSecurityUnlock(state);
    if (broadcast && activeUserIDRef.current) {
      void publishSecurityUnlockToWorker(activeUserIDRef.current, state, runtimePluginsRef.current);
    }
  }, []);

  const lockSecurity = useCallback(() => {
    applySecurityUnlock(emptySecurityUnlockState, true);
    setSecurityUnlockIdentityID(null);
    setSecurityUnlockRecipientKeyIDs([]);
    setSecurityUnlockFallbackEmail("");
    securityUnlockCallbackRef.current = null;
    const plugin = securityUnlockPlugin(runtimePluginsRef.current.all);
    addToast(plugin?.lockedToast || "Security keys locked.");
  }, [addToast, applySecurityUnlock]);

  const openSecurityUnlock = useCallback((identityID?: number, onUnlocked?: (state: SecurityUnlockState) => void, recipientKeyIDs: string[] = [], fallbackEmail = "") => {
    const plugin = securityUnlockPlugin(runtimePluginsRef.current.all);
    if (!plugin) {
      addToast("Message security is still loading. Try again in a moment.", "error");
      return;
    }
    setSecurityUnlockIdentityID(identityID || null);
    setSecurityUnlockRecipientKeyIDs(recipientKeyIDs);
    setSecurityUnlockFallbackEmail(fallbackEmail);
    securityUnlockCallbackRef.current = onUnlocked || null;
    setSecurityUnlockOpen(true);
  }, [addToast]);

  const closeSecurityUnlock = useCallback(() => {
    setSecurityUnlockOpen(false);
    setSecurityUnlockIdentityID(null);
    setSecurityUnlockRecipientKeyIDs([]);
    setSecurityUnlockFallbackEmail("");
    securityUnlockCallbackRef.current = null;
  }, []);

  useEffect(() => {
    if (!securityUnlock.unlockedUntil) return;
    const delay = Math.max(0, securityUnlock.unlockedUntil - Date.now());
    const timer = window.setTimeout(() => applySecurityUnlock(emptySecurityUnlockState, true), delay);
    return () => window.clearTimeout(timer);
  }, [applySecurityUnlock, securityUnlock.unlockedUntil]);

  useEffect(() => {
    const userID = bootstrap?.user?.id || 0;
    if (!userID || !("serviceWorker" in navigator)) return;
    let cancelled = false;
    function onMessage(event: MessageEvent) {
      const data = event.data as { type?: string; userID?: number; state?: unknown };
      if (data?.type === "rolltop:security-unlock-request" && data.userID === userID && securityUnlockRef.current.unlockedUntil > Date.now()) {
        void publishSecurityUnlockToWorker(userID, securityUnlockRef.current, runtimePluginsRef.current);
        return;
      }
      if (data?.type !== "rolltop:security-unlock-state" || data.userID !== userID || !data.state) return;
      const plugin = securityUnlockPlugin(runtimePluginsRef.current.all);
      if (!plugin) return;
      void plugin.restoreUnlockState(data.state).then((state) => {
        if (cancelled) return;
        securityUnlockRef.current = state;
        setSecurityUnlock(state);
        if (state.keys.length > 0) {
          setSecurityUnlockOpen(false);
          setSecurityUnlockIdentityID(null);
          const callback = securityUnlockCallbackRef.current;
          securityUnlockCallbackRef.current = null;
          callback?.(state);
        }
      });
    }
    navigator.serviceWorker.addEventListener("message", onMessage);
    requestSecurityUnlockFromWorker(userID);
    return () => {
      cancelled = true;
      navigator.serviceWorker.removeEventListener("message", onMessage);
    };
  }, [bootstrap?.user?.id]);

  // setNotificationTopic is the one way either switch changes. A browser told
  // about nothing keeps no push subscription; the first topic switched on asks
  // for permission and subscribes, and every change after it saves the
  // endpoint again with the new topics.
  const commitNotificationTopics = useCallback((topics: NotificationTopics) => {
    storeNotificationTopics(topics);
    notificationTopicsRef.current = topics;
    setNotificationTopics(topics);
  }, []);

  const applyNotificationTopic = useCallback(async (topic: NotificationTopic, on: boolean) => {
    if (!("Notification" in window)) {
      addToast("This browser does not support notifications.", "error");
      return;
    }
    const current = notificationTopicsRef.current;
    const next = withNotificationTopic(current, topic, on);
    const label = topic === "mail" ? "Mail notifications" : "Calendar reminders";
    if (!anyNotificationTopic(next)) {
      if (bootstrap?.csrf && webPushSupported()) {
        try {
          await unsubscribeWebPush(bootstrap.csrf);
        } catch (err) {
          // Only the browser's own push calls throw here (a failed server
          // delete is swallowed), and the subscription may still be live, so
          // the switch keeps showing what still reaches this browser.
          addToast(`Notifications could not be paused: ${messageFromError(err)}`, "error");
          return;
        }
      }
      commitNotificationTopics(next);
      addToast("Notifications paused for this browser.");
      return;
    }
    if (!anyNotificationTopic(current)) {
      const result = Notification.permission === "granted" ? "granted" : await Notification.requestPermission();
      if (result !== "granted") {
        commitNotificationTopics(noNotificationTopics);
        addToast("Notifications were not enabled.", "error");
        return;
      }
    }
    if (webPushSupported()) {
      if (!bootstrap?.csrf || !bootstrap.user) {
        addToast("Sign in before enabling notifications.", "error");
        return;
      }
      try {
        await subscribeWebPush(bootstrap.csrf, bootstrap.user.id, next);
      } catch (err) {
        // A browser that was notified keeps what it had; one that was not
        // stays off. Either way the server holds what this browser shows.
        if (!anyNotificationTopic(current)) commitNotificationTopics(noNotificationTopics);
        addToast(messageFromError(err), "error");
        return;
      }
    }
    commitNotificationTopics(next);
    addToast(`${label} ${on ? "on" : "off"} for this browser.`);
  }, [addToast, bootstrap?.csrf, bootstrap?.user, commitNotificationTopics]);

  const applyAndroidNotificationTopic = useCallback(async (topic: NotificationTopic, on: boolean) => {
    const current = androidNotificationsRef.current;
    if (!current?.available) return;
    const label = topic === "mail" ? "Mail notifications" : "Calendar reminders";
    try {
      const saved = await setAndroidNotificationTopics(withNotificationTopic({ mail: current.mail, calendar: current.calendar }, topic, on));
      androidNotificationsRef.current = saved;
      setAndroidNotifications(saved);
      addToast(`${label} ${on ? "on" : "off"} on this device.`);
    } catch (err) {
      addToast(messageFromError(err), "error");
    }
  }, [addToast]);

  // Topic changes run one after another: each starts from what the one before
  // it committed. Run side by side, two quick clicks both started from the
  // same topics and the slower save won with a choice nobody made.
  const notificationTopicQueueRef = useRef<Promise<void>>(Promise.resolve());
  const setNotificationTopic = useCallback((topic: NotificationTopic, on: boolean) => {
    const run = notificationTopicQueueRef.current.then(() => (
      androidNativeAvailable() ? applyAndroidNotificationTopic(topic, on) : applyNotificationTopic(topic, on)
    ));
    notificationTopicQueueRef.current = run.catch(() => undefined);
    return run;
  }, [applyAndroidNotificationTopic, applyNotificationTopic]);

  // Every tab and installed app of this browser shares one push endpoint and
  // one stored choice. A tab that kept its own copy would post it back on its
  // next resubscribe, or start its next switch from it, and undo a change made
  // in another window -- so each follows the stored choice as it changes.
  useEffect(() => {
    const onStorage = (event: StorageEvent) => {
      if (event.key !== null && event.key !== notificationTopicsKey) return;
      const topics = initialNotificationTopics();
      notificationTopicsRef.current = topics;
      setNotificationTopics(topics);
    };
    window.addEventListener("storage", onStorage);
    return () => window.removeEventListener("storage", onStorage);
  }, []);

  useEffect(() => {
    if (!notificationsEnabled || !bootstrap?.user || !bootstrap.csrf || !webPushSupported()) return;
    let cancelled = false;
    void subscribeWebPush(bootstrap.csrf, bootstrap.user.id, notificationTopicsRef.current).catch((err) => {
      if (cancelled) return;
      commitNotificationTopics(noNotificationTopics);
      addToast(messageFromError(err), "error");
    });
    return () => {
      cancelled = true;
    };
  }, [addToast, bootstrap?.csrf, bootstrap?.user, commitNotificationTopics, notificationsEnabled]);

  // The app's choice is read when the reader signs in and again whenever the
  // page comes back into view: what Android allows changes in its own
  // settings, and the permission question is answered outside the page.
  useEffect(() => {
    if (!bootstrap?.user || !androidNativeAvailable()) return;
    let cancelled = false;
    const refresh = () => {
      if (document.visibilityState !== "visible") return;
      void androidNotificationTopics().then((topics) => {
        if (cancelled) return;
        androidNotificationsRef.current = topics;
        setAndroidNotifications(topics);
      });
    };
    refresh();
    document.addEventListener("visibilitychange", refresh);
    window.addEventListener("focus", refresh);
    return () => {
      cancelled = true;
      document.removeEventListener("visibilitychange", refresh);
      window.removeEventListener("focus", refresh);
    };
  }, [bootstrap?.user?.id]);

  useEffect(() => {
    if (!bootstrap?.user || !androidNativeAvailable()) return;
    void registerAndroidPush().catch(() => {
      // Older APKs may load a newer web bundle before their in-place update.
    });
  }, [bootstrap?.user?.id]);

  const notifyNewMail = useCallback((count: number, run: SyncRun | null) => {
    if (!notificationTopics.mail || !("Notification" in window) || Notification.permission !== "granted" || count <= 0) return;
    if (webPushSupported()) return;
    const messageID = run?.latest_new_message_id || 0;
    const single = count === 1 && messageID > 0;
    const targetURL = single ? messageURL(messageID, "", [], defaultMailURL) : defaultMailURL;
    const sender = displayNotificationSender(run?.latest_new_from || "");
    const subject = truncateNotificationText(run?.latest_new_subject || "", 110);
    const title = sender ? `rolltop - ${sender}` : "rolltop";
    const fallback = count === 1 ? "1 new message synced." : `${count} new messages synced.`;
    const body = subject
      ? count === 1 ? subject : `${count} new messages synced. Latest: ${subject}`
      : fallback;
    const notification = new Notification(title, {
      body,
      tag: "rolltop-new-mail",
      icon: notificationIconURL,
      badge: notificationBadgeURL,
      data: { url: targetURL, messageID: single ? messageID : 0 }
    });
    notification.onclick = () => {
      notification.close();
      window.focus();
      if (single) api.prewarmMessage(messageID);
      else if (bootstrap?.user) api.prefetchMail(bootstrap.user.id, null, 1, loadMailSortOrder(bootstrap.user.id));
      navigate(targetURL);
    };
    if (single) api.prewarmMessage(messageID);
    else if (bootstrap?.user) api.prefetchMail(bootstrap.user.id, null, 1, loadMailSortOrder(bootstrap.user.id));
  }, [bootstrap?.user, navigate, notificationTopics.mail]);

  // The event-stream effect reads notifyNewMail through a ref so a new callback
  // identity (it changes whenever notification settings or the bootstrap object
  // change) does not re-run that effect and tear down the EventSource.
  const notifyNewMailRef = useRef(notifyNewMail);
  useEffect(() => {
    notifyNewMailRef.current = notifyNewMail;
  }, [notifyNewMail]);

  // Calendar reminders reach a browser with Web Push through the service
  // worker, tab open or not. A browser without it -- a plain-http LAN install,
  // say -- gets them here instead, read off the reminder feed whenever the
  // server announces a chrome change (the reminder scheduler announces one when
  // it records a reminder). The cursor starts at the high-water mark, so a tab
  // that has just opened does not replay the morning's reminders.
  const calendarReminderCursorRef = useRef<number | null>(null);
  const calendarReminderBusyRef = useRef(false);
  const notifyCalendarReminders = useCallback(async () => {
    if (!bootstrap?.user || !notificationTopics.calendar || !("Notification" in window) || Notification.permission !== "granted") return;
    if (webPushSupported() || calendarReminderBusyRef.current) return;
    calendarReminderBusyRef.current = true;
    try {
      const cursor = calendarReminderCursorRef.current;
      const feed = await api.calendarReminderNotifications(cursor);
      if (feed.user_id !== bootstrap.user.id) return;
      calendarReminderCursorRef.current = feed.cursor;
      if (cursor === null) return;
      for (const reminder of feed.reminders) {
        const notification = new Notification(reminder.title || "Upcoming event", {
          body: reminderBody(reminder),
          tag: `rolltop-calendar-reminder-${reminder.event_id}`,
          icon: calendarNotificationIconURL,
          badge: notificationBadgeURL
        });
        // A plain Notification has no action buttons, so the click itself
        // opens the calendar with the "remind me later" picker up; closing
        // the notification is the dismissal.
        notification.onclick = () => {
          notification.close();
          window.focus();
          navigate(`${reminder.url || "/calendar"}?remind=${reminder.event_id}`);
        };
      }
    } catch {
      // The next chrome event asks again; a missed read costs nothing durable.
    } finally {
      calendarReminderBusyRef.current = false;
    }
  }, [bootstrap?.user, navigate, notificationTopics.calendar]);
  const notifyCalendarRemindersRef = useRef(notifyCalendarReminders);
  useEffect(() => {
    notifyCalendarRemindersRef.current = notifyCalendarReminders;
  }, [notifyCalendarReminders]);
  useEffect(() => {
    // A new user starts from their own high-water mark.
    calendarReminderCursorRef.current = null;
    void notifyCalendarRemindersRef.current();
  }, [bootstrap?.user?.id, notificationTopics.calendar]);

  // When someone returns to an idle tab, warm All Mail before they click it.
  useEffect(() => {
    if (!bootstrap?.user) return;
    const userID = bootstrap.user.id;
    function onMouseMove() {
      const now = Date.now();
      const inactiveFor = now - lastMouseActivityAt.current;
      lastMouseActivityAt.current = now;
      if (inactiveFor < allMailWakePrefetchAfterMS) return;
      if (now - lastAllMailWakePrefetchAt.current < allMailWakePrefetchAfterMS) return;
      lastAllMailWakePrefetchAt.current = now;
      api.prefetchMail(userID, null, 1, loadMailSortOrder(userID));
    }
    window.addEventListener("mousemove", onMouseMove, { passive: true });
    return () => window.removeEventListener("mousemove", onMouseMove);
  }, [bootstrap?.user?.id]);

  // The event stream keeps chrome data hot without each view polling for folder
  // counts or sync progress. Malformed events are ignored so cached views remain usable.
  useEffect(() => {
    if (!bootstrap?.user) return;
    const events = new EventSource("/api/events");
    events.addEventListener("chrome", (event) => {
      try {
        const chrome = JSON.parse((event as MessageEvent).data) as ChromeEvent;
        setBootstrap((current) => current ? {
          ...current,
          mailboxes: chrome.mailboxes,
          sync_running: chrome.sync_running,
          latest_sync_run: chrome.latest_sync_run,
          active_sync_runs: chrome.active_sync_runs || [],
          unfinished_move_run: chrome.unfinished_move_run ?? null,
          server_started_at: chrome.server_started_at || current.server_started_at,
          server_uptime_seconds: chrome.server_uptime_seconds ?? current.server_uptime_seconds,
          build_version: chrome.build_version || current.build_version,
          build_date: chrome.build_date || current.build_date,
          build_label: chrome.build_label || current.build_label,
          build_commit: chrome.build_commit ?? current.build_commit,
          public_site_url: chrome.public_site_url || current.public_site_url,
          mail_generation: chrome.mail_generation ?? current.mail_generation,
          swipe_preferences: chrome.swipe_preferences || current.swipe_preferences,
          effective_archive_mailboxes: chrome.effective_archive_mailboxes || current.effective_archive_mailboxes,
          mail_categories: chrome.mail_categories || current.mail_categories,
          mail_categories_pending: chrome.mail_categories_pending ?? current.mail_categories_pending
        } : current);
        if (chrome.latest_sync_run) {
          const previous = lastNotify.current;
          const newMessages = chrome.latest_sync_run.new_messages || 0;
          if (previous && previous.id === chrome.latest_sync_run.id && newMessages > previous.stored) {
            notifyNewMailRef.current(newMessages - previous.stored, chrome.latest_sync_run);
          } else if (previous && previous.id !== chrome.latest_sync_run.id && newMessages > 0) {
            notifyNewMailRef.current(newMessages, chrome.latest_sync_run);
          }
          lastNotify.current = { id: chrome.latest_sync_run.id, stored: newMessages };
        }
        void notifyCalendarRemindersRef.current();
        // Anything waiting on work the server is doing — a queued move settling
        // its rows — waits on this rather than on a timer of its own. It says a
        // snapshot arrived and was applied, so it belongs to the snapshot that
        // parsed: an unreadable event would otherwise send every waiter back to
        // the server having learned nothing.
        notifyChromeEvent();
      } catch {
        // Cached/offline views should stay usable if an event is malformed or missed.
      }
    });
    return () => {
      events.close();
    };
    // Keyed on the stable user id, not the bootstrap.user object or notifyNewMail:
    // a bootstrap refresh that leaves the same user signed in must not reconnect
    // the stream. notifyNewMail is reached through notifyNewMailRef instead.
  }, [bootstrap?.user?.id]);

  // Rows a mutation is about to remove are hidden from every mail list at once,
  // so the drag/drop path and the thread header's own moves dismiss identically.
  const setMessagesHidden = useCallback((messageIDs: number[], hidden: boolean) => {
    if (messageIDs.length === 0) return;
    setHiddenMessageIDs((current) => {
      const next = new Set(current);
      messageIDs.forEach((id) => hidden ? next.add(id) : next.delete(id));
      return next;
    });
  }, []);

  // Folder drag/drop hides rows optimistically only for moves. Ctrl/Cmd-drag
  // copies messages to the destination and leaves the source list untouched.
  const moveMessages = useCallback(
    async (messageIDs: number[], mailbox: MoveTarget, action: MessageTransferAction = "move") => {
      if (!bootstrap?.csrf) return;
      const ids = Array.from(new Set(messageIDs.filter((id) => Number.isFinite(id) && id > 0)));
      if (ids.length === 0) return;
      const copying = action === "copy";
      // A drop is a filing like any other, and it is recorded like one: the
      // app-wide hidden set covers the lists open in this tab and nothing else,
      // so a reload or a cached page drew the row again. The record names the
      // destination and no source folder - a drag holds the folder it landed on,
      // not the one each message came from - and it replaces whatever record the
      // message already had, which is how mail dragged back out of Trash stops
      // being judged by the delete that put it there.
      if (!copying) {
        setMessagesHidden(ids, true);
        recordFiledMessages(ids.map((id) => ({ id, toMailboxID: mailbox.id })));
        api.forgetMessages(ids);
      }
      const verb = copying ? "Copying" : "Moving";
      const toastID = addToast(`${verb} ${messageCountLabel(ids.length)} to ${mailbox.name}...`, "loading");
      try {
        if (copying) {
          const data = await api.bulkCopyMessages(bootstrap.csrf, ids, mailbox.id);
          if (data.queued) {
            updateToast(toastID, `Copy task started for ${messageCountLabel(ids.length)}.`, "success");
          } else {
            updateToast(toastID, `Copied ${messageCountLabel(data.copied ?? ids.length)} to ${mailbox.name}.`, "success");
          }
          return;
        }
        const data = ids.length === 1
          ? await api.moveMessage(bootstrap.csrf, ids[0], mailbox.id).then((res) => ({ ...res, queued: false, moved: 1 }))
          : await api.bulkMoveMessages(bootstrap.csrf, ids, mailbox.id);
        if (data.queued) {
          updateToast(toastID, `Move task started for ${messageCountLabel(ids.length)}.`, "success");
        } else {
          updateToast(toastID, `Moved ${messageCountLabel(data.moved ?? ids.length)} to ${mailbox.name}.`, "success");
        }
      } catch (err) {
        // A drop that the server refused moved nothing, so the rows come back:
        // unlike Delete, nobody asked for them to be out of the way - they were
        // asked to be somewhere else, and they are not there.
        if (!copying) {
          releaseFiledMessages(ids);
          setMessagesHidden(ids, false);
        }
        updateToast(toastID, `${copying ? "Copy" : "Move"} failed: ${messageFromError(err)}`, "error");
      }
    },
    [addToast, bootstrap?.csrf, setMessagesHidden, updateToast]
  );

  // Dropping mail on a category is a correction about its senders, not a move:
  // the messages stay in their folder, so nothing is hidden on the way out. The
  // one exception is a category list, which the filed mail does leave — and it
  // leaves along with every other message from the same senders, so the cached
  // pages are dropped rather than patched row by row.
  const fileMessagesInCategory = useCallback(
    async (messageIDs: number[], category: MailCategoryTarget) => {
      if (!bootstrap?.csrf) return;
      const ids = Array.from(new Set(messageIDs.filter((id) => Number.isFinite(id) && id > 0)));
      if (ids.length === 0) return;
      const openCategory = mailViewCategory(mailRoute(location.path).view);
      const leavingOpenList = openCategory !== "" && openCategory !== category.name;
      if (leavingOpenList) setMessagesHidden(ids, true);
      const toastID = addToast(`Filing ${messageCountLabel(ids.length)} under ${category.label}...`, "loading");
      try {
        const result = await api.setMessageCategory(bootstrap.csrf, ids, category.name);
        const senderCount = result.senders?.length ?? (result.sender ? 1 : 0);
        const who = senderCount > 1 ? `${senderCount.toLocaleString()} senders` : (result.sender || "Sender");
        const moved = result.moved > 0 ? ` ${messageCountLabel(result.moved)} moved.` : "";
        updateToast(toastID, `${who} now files under ${category.label}.${moved}`, "success");
        if (bootstrap.user) api.clearMailCache(bootstrap.user.id);
        await refreshBootstrap();
      } catch (err) {
        updateToast(toastID, `Filing under ${category.label} failed: ${messageFromError(err)}`, "error");
      } finally {
        // The hide covers the round trip only. Filing a category leaves the
        // message where it is and keeps its ID, so a row left hidden would stay
        // hidden in every other list too - the hidden set is app-wide and
        // nothing else clears it. Releasing it here hands the decision back to
        // the reloaded list, which the bumped mail generation has already asked
        // for: the filed rows are gone from the category they left, and present
        // everywhere they still belong.
        if (leavingOpenList) setMessagesHidden(ids, false);
      }
    },
    [addToast, bootstrap?.csrf, bootstrap?.user, location.path, refreshBootstrap, setMessagesHidden, updateToast]
  );

  const logout = useCallback(async () => {
    if (!bootstrap?.csrf) return;
    bootstrapGenerationRef.current += 1;
    const csrf = bootstrap.csrf;
    const cleanup: Promise<unknown>[] = [];
    if (webPushSupported()) cleanup.push(unsubscribeWebPush(csrf));
    if (androidNativeAvailable()) {
      cleanup.push((async () => {
        try {
          const subscription = await androidPushSubscription();
          if (subscription) await api.deletePushSubscription(csrf, subscription.endpoint);
        } finally {
          await unregisterAndroidPush();
        }
      })());
    }
    await Promise.allSettled(cleanup);
    const userID = bootstrap.user?.id;
    try {
      await endSession(csrf);
      setSessionLeftOpen(false);
    } catch {
      // Said on the sign-in page, where it stays until the session is ended.
      setSessionLeftOpen(true);
    } finally {
      // Tear down the local session whether or not the server round trip
      // succeeded: a network error must not leave the user in a half-signed-out
      // state with no way back to /login. A server cookie that was not cleared
      // is re-discovered by the next bootstrap; locally we always end up signed
      // out.
      bootstrapGenerationRef.current += 1;
      if (userID) api.forgetUserMail(userID);
      applySecurityUnlock(emptySecurityUnlockState, true);
      setSecurityUnlockOpen(false);
      setSecurityUnlockIdentityID(null);
      securityUnlockCallbackRef.current = null;
      setBootstrap((current) => (current ? { ...current, user: null, mailboxes: [] } : current));
      navigate("/login");
    }
  }, [applySecurityUnlock, bootstrap?.csrf, bootstrap?.user, navigate]);

  const endOpenSession = useCallback(async () => {
    await endSession(bootstrap?.csrf || "");
    setSessionLeftOpen(false);
  }, [bootstrap?.csrf]);

  const openCompose = useCallback((query = "") => {
    setComposeOverlayQuery(query.replace(/^\?/, ""));
  }, []);

  // Events entered and mail sent offline go the moment the server is back,
  // whatever view is open; the calendar and the sidebar only draw them.
  useCalendarOutboxFlush(bootstrap?.user?.id || 0, bootstrap?.csrf || "", addToast);
  useMailOutboxFlush(bootstrap?.user?.id || 0, bootstrap?.csrf || "", addToast);

  const unlockPlugin = securityUnlockPlugin(runtimePlugins.all);
  const pluginViews = useMemo(
    () => appViews(runtimePlugins).map(({ path, label, icon }) => ({ path, label, icon })),
    [runtimePlugins]
  );

  if (!bootstrap) {
    return (
      <main className="startup-page" aria-busy={!bootError} aria-label={!bootError ? "Loading Rolltop" : undefined}>
        <div className="startup-content">
          <LogoMark className="startup-logo" />
          {bootError ? <div className="error">{bootError}</div> : null}
        </div>
        <ToastStack toasts={toasts} onDismiss={removeToast} />
      </main>
    );
  }

  if (!bootstrap.users_exist || !bootstrap.user) {
    return (
      <>
        {!bootstrap.users_exist ? (
          <SetupPage csrf={bootstrap.csrf} onReady={refreshBootstrap} navigate={navigate} />
        ) : location.path === "/reset-password" ? (
          <PasswordResetPage csrf={bootstrap.csrf} token={new URLSearchParams(location.search).get("token") || ""} onReady={refreshBootstrap} navigate={navigate} />
        ) : (
          <LoginPage csrf={bootstrap.csrf} authProviders={bootstrap.auth_providers || []} secondFactorPending={Boolean(bootstrap.second_factor_pending)} endOpenSession={sessionLeftOpen ? endOpenSession : null} onReady={refreshBootstrap} navigate={navigate} />
        )}
        <ToastStack toasts={toasts} onDismiss={removeToast} />
      </>
    );
  }

  return (
    <>
      <AppShell
        user={bootstrap.user}
        csrf={bootstrap.csrf}
        mailboxes={bootstrap.mailboxes || []}
        latestSyncRun={bootstrap.latest_sync_run || null}
        activeSyncRuns={bootstrap.active_sync_runs || []}
        unfinishedMoveRun={bootstrap.unfinished_move_run || null}
        syncRunning={Boolean(bootstrap.sync_running)}
        accountNeedsPassword={Boolean(bootstrap.account_needs_password)}
        accountNotice={bootstrap.account_notice || ""}
        databaseUnavailable={Boolean(bootstrap.database_unavailable)}
        enabledPlugins={bootstrap.enabled_plugins || []}
        pluginViews={pluginViews}
        mailCategories={bootstrap.mail_categories || []}
        mailCategoriesPending={bootstrap.mail_categories_pending || 0}
        mailGeneration={bootstrap.mail_generation || 0}
        serverStartedAt={bootstrap.server_started_at || ""}
        serverUptimeSeconds={bootstrap.server_uptime_seconds || 0}
        buildVersion={bootstrap.build_version || ""}
        buildDate={bootstrap.build_date || ""}
        buildLabel={bootstrap.build_label || ""}
        buildCommit={bootstrap.build_commit || ""}
        location={location}
        navigate={navigate}
        onMoveMessages={moveMessages}
        onFileMessagesInCategory={fileMessagesInCategory}
        openCompose={openCompose}
        refreshChrome={refreshBootstrap}
        notificationTopics={shownNotificationTopics}
        notificationScope={notificationScope}
        setNotificationTopic={setNotificationTopic}
        securityUnlockAvailable={Boolean(unlockPlugin)}
        securityUnlock={securityUnlock}
        openSecurityUnlock={openSecurityUnlock}
        lockSecurity={lockSecurity}
        logout={logout}
      >
        <RouteView
          csrf={bootstrap.csrf}
          user={bootstrap.user}
          mailboxes={bootstrap.mailboxes || []}
          latestSyncRun={bootstrap.latest_sync_run || null}
          activeSyncRuns={bootstrap.active_sync_runs || []}
          syncRunning={Boolean(bootstrap.sync_running)}
          mailGeneration={bootstrap.mail_generation || 0}
          swipePreferences={bootstrap.swipe_preferences || defaultSwipePreferences()}
          archiveMailboxes={bootstrap.effective_archive_mailboxes || []}
          mailCategories={bootstrap.mail_categories || []}
          enabledPlugins={bootstrap.enabled_plugins || []}
          availableThemes={bootstrap.available_themes || []}
          location={location}
          navigate={navigate}
          replaceRoute={replaceRoute}
          hiddenMessageIDs={hiddenMessageIDs}
          setMessagesHidden={setMessagesHidden}
          openCompose={openCompose}
          refreshChrome={refreshBootstrap}
          runtimePlugins={runtimePlugins}
          reloadRuntimePlugins={reloadRuntimePlugins}
          securityUnlock={securityUnlock}
          openSecurityUnlock={openSecurityUnlock}
          notificationTopics={shownNotificationTopics}
          notificationScope={notificationScope}
          setNotificationTopic={setNotificationTopic}
          addToast={addToast}
        />
      </AppShell>
      {composeOverlayQuery !== null ? (
        <ComposeOverlay
          userID={bootstrap.user.id}
          csrf={bootstrap.csrf}
          query={composeOverlayQuery}
          securityEnabled={Boolean(unlockPlugin)}
          securityPlugins={runtimePlugins.all}
          securityUnlock={securityUnlock}
          openSecurityUnlock={openSecurityUnlock}
          addToast={addToast}
          onClose={() => setComposeOverlayQuery(null)}
        />
      ) : null}
      {securityUnlockOpen && unlockPlugin ? (
        <unlockPlugin.UnlockDialog
          userID={bootstrap.user.id}
          identityID={securityUnlockIdentityID}
          recipientKeyIDs={securityUnlockRecipientKeyIDs}
          fallbackEmail={securityUnlockFallbackEmail}
          onClose={closeSecurityUnlock}
          onUnlocked={(state) => {
            applySecurityUnlock(state, true);
            setSecurityUnlockIdentityID(null);
            setSecurityUnlockRecipientKeyIDs([]);
            setSecurityUnlockFallbackEmail("");
            const callback = securityUnlockCallbackRef.current;
            securityUnlockCallbackRef.current = null;
            callback?.(state);
          }}
          addToast={addToast}
        />
      ) : null}
      <ToastStack toasts={toasts} onDismiss={removeToast} />
    </>
  );
}
