// File overview: Compose, reply, and forward UI. It owns local recovery, templates, recipient
// chips, identity choice, file uploads, inline media CIDs, and optional photo resizing.

import { useEffect, useMemo, useRef, useState } from "react";
import type { ClipboardEvent, DragEvent, FormEvent, KeyboardEvent as ReactKeyboardEvent } from "react";
import { api } from "../../api";
import type { LocationState, Toast } from "../../appTypes";
import type { ContactAutocomplete, ComposeAttachmentUpload, ComposeExistingAttachment, ComposeForm, ComposeIdentity } from "../../types";
import { Icon, LogoMark } from "../../components/Icon";
import { EmailAddressText, EmailAddressWarning } from "../../components/EmailAddress";
import { formatAddress, splitAddressList } from "../../lib/addresses";
import { messageFromError } from "../../lib/errors";
import { isSendChord } from "../../lib/keyboard";
import { loadCompose, type ComposeStart } from "../../lib/composeLoad";
import { enqueueMail, keepForEditing, removeQueuedMail } from "../../lib/mailOutbox";
import { useServerReachable } from "../../lib/offline";
import { newRequestID } from "../../lib/requestID";
import { sendUnanswered, sendUnconfirmed } from "./sendFailure";
import { zipArchiveName, zipFile, zipSupported } from "../../lib/zip";
import { composeTextFromHTML, convertTextNewlinesToBreaks, textToHTML } from "../../lib/html";
import { editorSafeContent } from "../../lib/sanitizeHTML";
import { hasParkedImages, parkQuotedRemoteContent, restoreQuotedRemoteContent } from "../../lib/quotedRemote";
import { defaultMailURL, messageBackURL } from "../../lib/routes";
import {
  clearComposeRecovery,
  composeContentEqual,
  loadComposeRecovery,
  loadComposeTemplates,
  saveComposeRecovery,
  saveComposeTemplates,
  type LocalComposeContent,
  type LocalComposeRecovery,
  type LocalComposeTemplate
} from "../../lib/composeLocal";
import {
  androidContactSuggestions,
  androidNativeAvailable,
  loadAndroidSharedFiles,
  pickAndroidContactEmail,
  requestAndroidContactAccess
} from "../../lib/androidNative";
import type { AndroidContactAccess, NativeContactEmail } from "../../lib/androidNative";
import type { RuntimePlugin } from "../../plugins/runtime";
import { useComposeSecurity } from "../../plugins/composeSecurity";
import type { ComposeSecurityUnlockState, OpenComposeSecurityUnlock } from "../../plugins/composeSecurity";

/**
 * ComposeSendOutcome is what a completed send tells its host. Only the filing
 * matters so far: a reply that archived the message it answers has taken that
 * conversation out of the list the reader came from, so the thread behind the
 * composer is no longer somewhere they can be left standing.
 */
export type ComposeSendOutcome = { archived: boolean };

const ATTACHMENT_WARNING_BYTES = 20 * 1024 * 1024;
const RESIZE_PHOTO_MAX_EDGE = 1920;
const RESIZE_PHOTO_QUALITY = 0.82;
// A file attached above this size is offered as a ZIP first. The reader decides:
// a ZIP is smaller for documents and spreadsheets and barely smaller for photos
// and videos, and some recipients would rather get the file itself.
const ZIP_OFFER_BYTES = 10 * 1024 * 1024;
// A ZIP that saves less than this is not worth the extra step for the
// recipient, so the original is attached instead and the reader is told why.
const ZIP_MIN_SAVING = 0.05;
// ZIP without ZIP64 cannot describe an entry this large, and no provider would
// accept the message anyway.
const ZIP_MAX_BYTES = 0xffffffff - 1;
const ARCHIVE_EXTENSIONS = new Set(["zip", "7z", "rar", "gz", "tgz", "bz2", "xz", "zst"]);

type ZipInProgress = { id: string; filename: string; size: number };

type ComposeAttachment = ComposeAttachmentUpload & {
  id: string;
  objectURL?: string;
};

const noAttachments: ComposeAttachmentUpload[] = [];

/** Floating compose dialog used by the shell for new mail, replies, and forwards. */
export function ComposeOverlay({
  userID,
  csrf,
  query,
  securityEnabled,
  securityPlugins,
  securityUnlock,
  openSecurityUnlock,
  addToast,
  onClose
}: {
  userID: number;
  csrf: string;
  query: string;
  securityEnabled: boolean;
  securityPlugins: readonly RuntimePlugin[];
  securityUnlock: ComposeSecurityUnlockState;
  openSecurityUnlock: OpenComposeSecurityUnlock;
  addToast: (message: string, kind?: Toast["kind"]) => number;
  onClose: () => void;
}) {
  const [start, setStart] = useState<ComposeStart | null>(null);
  const [error, setError] = useState("");
  const [minimized, setMinimized] = useState(false);

  useEffect(() => {
    let cancelled = false;
    setStart(null);
    setError("");
    setMinimized(false);
    loadCompose(userID, query)
      .then((data) => {
        if (!cancelled) setStart(data);
      })
      .catch((err) => {
        if (!cancelled) setError(messageFromError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [query, userID]);

  return (
    <div className={`compose-popover ${minimized ? "minimized" : ""}`} role="dialog" aria-label="Compose message">
      {error ? <div className="error">{error}</div> : null}
      {start ? (
        <ComposeBox
          userID={userID}
          csrf={csrf}
          composeFrom={start.from}
          identities={start.identities}
          initial={start.form}
          initialAttachments={start.attachments}
          outboxID={start.outboxID}
          recoveryContext={query || "new"}
          minimized={minimized}
          securityEnabled={securityEnabled}
          securityPlugins={securityPlugins}
          securityUnlock={securityUnlock}
          openSecurityUnlock={openSecurityUnlock}
          addToast={addToast}
          onSent={onClose}
          onCancel={onClose}
          onMinimize={() => setMinimized((current) => !current)}
        />
      ) : (
        <div className="compose-window compose-loading">
          <div className="compose-head">
            <span className="compose-head-title">
              <LogoMark className="compose-head-mark" />
              <span>New Message</span>
            </span>
            <button className="ghost" type="button" title="Close" onClick={onClose}>
              <Icon name="close" />
            </button>
          </div>
          <div className="panel muted">Loading compose...</div>
        </div>
      )}
    </div>
  );
}

/** Full-page compose route, mainly useful for direct links or narrow layouts. */
export function ComposePage({
  userID,
  csrf,
  location,
  navigate,
  securityEnabled,
  securityPlugins,
  securityUnlock,
  openSecurityUnlock,
  addToast
}: {
  userID: number;
  csrf: string;
  location: LocationState;
  navigate: (url: string) => void;
  securityEnabled: boolean;
  securityPlugins: readonly RuntimePlugin[];
  securityUnlock: ComposeSecurityUnlockState;
  openSecurityUnlock: OpenComposeSecurityUnlock;
  addToast: (message: string, kind?: Toast["kind"]) => number;
}) {
  const [start, setStart] = useState<ComposeStart | null>(null);
  const [error, setError] = useState("");
  // Where this composer was opened from. Replying from a list is a round trip,
  // so finishing means going back to that list rather than to whichever one the
  // app happens to open on -- which is all a composer reached without a list
  // behind it can do.
  const backURL = messageBackURL(location, defaultMailURL);

  useEffect(() => {
    let cancelled = false;
    loadCompose(userID, location.search.replace(/^\?/, ""))
      .then((data) => {
        if (!cancelled) setStart(data);
      })
      .catch((err) => {
        if (!cancelled) setError(messageFromError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [location.search, userID]);

  return (
    <div className="compose-page">
      {error ? <div className="error">{error}</div> : null}
      {start ? (
        <ComposeBox
          userID={userID}
          csrf={csrf}
          composeFrom={start.from}
          identities={start.identities}
          initial={start.form}
          initialAttachments={start.attachments}
          outboxID={start.outboxID}
          recoveryContext={location.search.replace(/^\?/, "") || "new"}
          securityEnabled={securityEnabled}
          securityPlugins={securityPlugins}
          securityUnlock={securityUnlock}
          openSecurityUnlock={openSecurityUnlock}
          addToast={addToast}
          onSent={() => navigate(backURL)}
          onCancel={() => navigate(backURL)}
        />
      ) : (
        <div className="panel muted">Loading compose...</div>
      )}
    </div>
  );
}

/**
 * ComposeBox owns the mutable compose draft: contenteditable HTML, plain-text
 * fallback, From identity, recipient fields, files, inline media, and send state.
 */
export function ComposeBox({
  userID,
  csrf,
  composeFrom,
  identities = [],
  initial,
  initialAttachments = noAttachments,
  outboxID = "",
  recoveryContext = "",
  inline = false,
  minimized = false,
  securityEnabled = false,
  securityPlugins,
  securityUnlock,
  openSecurityUnlock,
  addToast,
  onSent,
  onCancel,
  onMinimize
}: {
  userID: number;
  csrf: string;
  composeFrom: string;
  identities?: ComposeIdentity[];
  initial: ComposeForm;
  /** Files a message out of the outbox already carries. */
  initialAttachments?: ComposeAttachmentUpload[];
  /** The waiting message this composer edits; it leaves the outbox once the
      edited one is sent or queued in its place. */
  outboxID?: string;
  recoveryContext?: string;
  inline?: boolean;
  minimized?: boolean;
  securityEnabled?: boolean;
  securityPlugins: readonly RuntimePlugin[];
  securityUnlock: ComposeSecurityUnlockState;
  openSecurityUnlock: OpenComposeSecurityUnlock;
  addToast: (message: string, kind?: Toast["kind"]) => number;
  /** Told what the send did, because filing the answered message away is what
      makes the view behind this composer stale. */
  onSent: (outcome: ComposeSendOutcome) => void;
  onCancel?: () => void;
  onMinimize?: () => void;
}) {
  const [form, setForm] = useState<ComposeForm>(initial);
  const [showCc, setShowCc] = useState(Boolean(initial.cc));
  const [showBcc, setShowBcc] = useState(Boolean(initial.bcc));
  const [sending, setSending] = useState(false);
  // Which button started the submit. A ref rather than state: it is read inside
  // the submit that the click itself triggers, and a state update would not have
  // landed by then.
  const archiveOnSend = useRef(false);
  // Whether a send is already on its way. `sending` cannot answer that: it is
  // state, so it is still false for every submit queued before React re-renders,
  // and two of those each reach api.send and mail the message twice.
  const sendInFlight = useRef(false);
  // The name the message is sent under, and the message it stands for. Pressing
  // Send again after a lost answer asks the server about the same send; any edit
  // makes it another message with a name of its own.
  const submissionRef = useRef({ requestID: "", content: "" });
  const reachable = useServerReachable();
  const [savingDraft, setSavingDraft] = useState(false);
  const [resizing, setResizing] = useState(false);
  const [attachments, setAttachments] = useState<ComposeAttachment[]>([]);
  // The quoted message has pictures the editor keeps parked.
  const [quotedImagesHidden, setQuotedImagesHidden] = useState(false);
  // Large files waiting for the reader to answer whether they should be zipped,
  // and the ones being zipped right now. Neither is an attachment yet, so the
  // send and the draft wait for both.
  const [zipOffer, setZipOffer] = useState<File[] | null>(null);
  const [zipping, setZipping] = useState<ZipInProgress[]>([]);
  const [fileDragActive, setFileDragActive] = useState(false);
  const fileDragDepth = useRef(0);
  // Bumped whenever the composer starts over on another message or goes away,
  // so a ZIP that finishes afterwards is not attached to a message it was never
  // dropped on.
  const attachmentGeneration = useRef(0);
  const [pendingRecovery, setPendingRecovery] = useState<LocalComposeRecovery | null>(null);
  const [recoveryReady, setRecoveryReady] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [editorRevision, setEditorRevision] = useState(0);
  const [templates, setTemplates] = useState<LocalComposeTemplate[]>(() => loadComposeTemplates(userID));
  const [templateName, setTemplateName] = useState("");
  const editorRef = useRef<HTMLDivElement | null>(null);
  const formRef = useRef<HTMLFormElement | null>(null);
  const templateMenuRef = useRef<HTMLDetailsElement | null>(null);
  const attachmentInputRef = useRef<HTMLInputElement | null>(null);
  const inlineMediaInputRef = useRef<HTMLInputElement | null>(null);
  const attachmentsRef = useRef<ComposeAttachment[]>([]);
  const recoveryTimerRef = useRef<number | null>(null);
  const baselineRef = useRef<LocalComposeContent | null>(null);
  const baselineAttachmentStateRef = useRef("");
  const nativeShareID = !inline ? new URLSearchParams(window.location.search).get("android_share") || "" : "";
  const localComposeContext = useMemo(
    () => composeLocalContext(recoveryContext, initial, inline),
    [recoveryContext, initial.draft_message_id, initial.in_reply_to_id, inline]
  );
  const primaryIdentity = useMemo(() => identities.find((identity) => identity.is_primary) || identities[0] || null, [identities]);
  const availableExistingAttachments = form.available_attachments || [];
  const includedExistingAttachmentIDs = form.include_attachment_ids || [];
  const forwardedMessageAttachment = form.forward_attachment_message_id ? form.forward_attachment || null : null;
  const includedExistingAttachments = useMemo(() => {
    const ids = new Set(includedExistingAttachmentIDs);
    return availableExistingAttachments.filter((attachment) => ids.has(attachment.id));
  }, [availableExistingAttachments, includedExistingAttachmentIDs]);
  const remainingExistingAttachmentCount = Math.max(0, availableExistingAttachments.length - includedExistingAttachments.length);
  const totalAttachmentBytes = useMemo(() => {
    const uploadBytes = attachments.reduce((total, attachment) => total + attachment.size, 0);
    const existingBytes = includedExistingAttachments.reduce((total, attachment) => total + attachment.size, 0);
    const forwardedBytes = forwardedMessageAttachment?.size || 0;
    return uploadBytes + existingBytes + forwardedBytes;
  }, [attachments, includedExistingAttachments, forwardedMessageAttachment]);
  const hasAttachmentWarning = totalAttachmentBytes > ATTACHMENT_WARNING_BYTES;
  const attachmentsPending = zipOffer !== null || zipping.length > 0;
  // Only a reply has something to file, so only a reply can send and archive.
  const canSendAndArchive = initial.in_reply_to_id > 0;
  const canResizePhotos = attachments.some((attachment) => isResizablePhoto(attachment.file));
  const selectedIdentity = identities.find((identity) => identity.id === (form.from_identity_id || primaryIdentity?.id || 0)) || primaryIdentity;
  const hasAttachedItems = attachments.length > 0 || includedExistingAttachments.length > 0 || Boolean(forwardedMessageAttachment);
  const recipientEmails = useMemo(() => recipientEmailAddresses([form.to, form.cc, form.bcc]), [form.to, form.cc, form.bcc]);
  const composeSecurity = useComposeSecurity({
    enabled: securityEnabled,
    plugins: securityPlugins,
    initial,
    selectedIdentity,
    recipientEmails,
    includedExistingAttachments,
    forwardedMessageAttachment,
    unlockState: securityUnlock,
    openUnlock: openSecurityUnlock,
    addToast
  });

  // A reply to an encrypted message carries the decrypted original in its quoted
  // body, and an encrypted compose holds plaintext that is meant to leave the
  // device only as ciphertext. Persisting either to localStorage would drop that
  // cleartext onto disk unencrypted, so recovery is disabled while the compose is
  // confidential -- initial.pgp_encrypted covers the reply-to-encrypted case even
  // if the user later toggles encryption off, since the quote is already present.
  const recoverySensitive = Boolean(initial.pgp_encrypted) || composeSecurity.encrypt;

  useEffect(() => (outboxID ? keepForEditing(outboxID) : undefined), [outboxID]);

  useEffect(() => {
    const initialForm = {
      ...initial,
      from_identity_id: initial.from_identity_id || primaryIdentity?.id || 0
    };
    const restored = initialAttachments.map(restoreComposeAttachment);
    const initialContent = composeEditorContent(initialEditorHTML(initial));
    connectInlineMedia(initialContent.content, restored);
    const initialHTML = initialContent.innerHTML;
    const baseline = localComposeContent(initialForm, recoverableEditorHTML(initialHTML));
    baselineRef.current = baseline;
    baselineAttachmentStateRef.current = composeAttachmentStateKey(initialForm, restored);
    setRecoveryReady(false);
    setPendingRecovery(null);
    setDirty(false);
    setForm(initialForm);
    setShowCc(Boolean(initial.cc));
    setShowBcc(Boolean(initial.bcc));
    setAttachments((current) => {
      revokeAttachmentObjectURLs(current);
      return restored;
    });
    attachmentGeneration.current += 1;
    setZipOffer(null);
    setZipping([]);
    fileDragDepth.current = 0;
    setFileDragActive(false);
    if (editorRef.current) {
      editorRef.current.innerHTML = initialHTML;
      setQuotedImagesHidden(hasParkedImages(editorRef.current));
      // Answering an existing message lands in the body: the recipient and
      // subject are already decided, so there is nothing else to fill in first.
      // A blank message keeps its caret free for the To field instead.
      placeInitialCaret(editorRef.current, initial.in_reply_to_id > 0);
    }
    const recovered = loadComposeRecovery(userID, localComposeContext);
    if (recovered && !composeContentEqual(recoveryContent(recovered), baseline)) {
      if (explicitServerComposeContext(recoveryContext, initial)) {
        setPendingRecovery(recovered);
        setDirty(true);
      } else {
        applyRecoveredContent(recovered, initialForm);
      }
    } else if (recovered) {
      clearComposeRecovery(userID, localComposeContext);
    }
    setRecoveryReady(true);
  }, [initial, initialAttachments, localComposeContext, primaryIdentity?.id, userID]);

  useEffect(() => {
    setTemplates(loadComposeTemplates(userID));
  }, [userID]);

  useEffect(() => {
    const closeTemplateMenu = (event: PointerEvent) => {
      const menu = templateMenuRef.current;
      if (!menu?.open || (event.target instanceof Node && menu.contains(event.target))) return;
      menu.open = false;
    };
    document.addEventListener("pointerdown", closeTemplateMenu);
    return () => document.removeEventListener("pointerdown", closeTemplateMenu);
  }, []);

  useEffect(() => {
    attachmentsRef.current = attachments;
  }, [attachments]);

  // A file dropped just beside the composer would otherwise be opened by the
  // browser in place of the app, taking the unsent message with it. Drop zones
  // elsewhere in the app handle their drops before the event reaches window.
  useEffect(() => {
    function holdFileDrop(event: globalThis.DragEvent) {
      if (!Array.from(event.dataTransfer?.types || []).includes("Files")) return;
      // A file input elsewhere on the page takes a dropped file by itself, and
      // cancelling the drop would take that away from it.
      if (event.target instanceof HTMLInputElement && event.target.type === "file") return;
      event.preventDefault();
    }
    window.addEventListener("dragover", holdFileDrop);
    window.addEventListener("drop", holdFileDrop);
    return () => {
      window.removeEventListener("dragover", holdFileDrop);
      window.removeEventListener("drop", holdFileDrop);
    };
  }, []);

  useEffect(() => () => {
    attachmentGeneration.current += 1;
    revokeAttachmentObjectURLs(attachmentsRef.current);
    if (recoveryTimerRef.current !== null) window.clearTimeout(recoveryTimerRef.current);
  }, []);

  useEffect(() => {
    if (!recoveryReady || pendingRecovery) return;
    const content = currentLocalComposeContent(form, editorRef.current);
    const contentChanged = baselineRef.current ? !composeContentEqual(content, baselineRef.current) : false;
    const attachmentsChanged = composeAttachmentStateKey(form, attachments) !== baselineAttachmentStateRef.current;
    setDirty(contentChanged || attachmentsChanged);
    if (recoveryTimerRef.current !== null) window.clearTimeout(recoveryTimerRef.current);
    recoveryTimerRef.current = null;
    // Never write confidential compose content to disk; also drop any entry a
    // context left behind before it became sensitive.
    if (recoverySensitive) {
      clearComposeRecovery(userID, localComposeContext);
      return;
    }
    if (!contentChanged) {
      clearComposeRecovery(userID, localComposeContext);
      return;
    }
    recoveryTimerRef.current = window.setTimeout(() => {
      recoveryTimerRef.current = null;
      saveComposeRecovery(userID, localComposeContext, content);
    }, 650);
  }, [attachments.length, editorRevision, form, localComposeContext, pendingRecovery, recoveryReady, recoverySensitive, userID]);

  useEffect(() => {
    if (!dirty) return;
    const warnBeforeUnload = (event: BeforeUnloadEvent) => {
      flushComposeRecovery();
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", warnBeforeUnload);
    return () => window.removeEventListener("beforeunload", warnBeforeUnload);
  }, [dirty, form, editorRevision, localComposeContext, userID]);

  // Android WebView can report the keyboard through VisualViewport before dvh
  // catches up. The popover sizes itself within its container so the persistent
  // mobile app bar remains visible and the action bar stays above the IME. The
  // inline composer sits in the page flow and only needs the height the reader
  // can actually see, which is what its own cap is measured against.
  useEffect(() => {
    const viewport = window.visualViewport;
    const updateViewport = () => {
      if (inline) {
        const visible = Math.max(1, Math.round(viewport?.height || window.innerHeight));
        formRef.current?.style.setProperty("--compose-visible-height", `${visible}px`);
        return;
      }
      const viewportTop = viewport?.offsetTop || 0;
      const viewportBottom = viewportTop + (viewport?.height || window.innerHeight);
      const containerTop = formRef.current?.parentElement?.getBoundingClientRect().top || 0;
      const visibleTop = Math.max(viewportTop, containerTop);
      const height = Math.max(1, Math.round(viewportBottom - visibleTop));
      const top = Math.max(0, Math.round(visibleTop - containerTop));
      formRef.current?.style.setProperty("--compose-viewport-height", `${height}px`);
      formRef.current?.style.setProperty("--compose-viewport-top", `${top}px`);
    };
    updateViewport();
    viewport?.addEventListener("resize", updateViewport);
    viewport?.addEventListener("scroll", updateViewport);
    window.addEventListener("resize", updateViewport);
    return () => {
      viewport?.removeEventListener("resize", updateViewport);
      viewport?.removeEventListener("scroll", updateViewport);
      window.removeEventListener("resize", updateViewport);
    };
  }, [inline]);

  useEffect(() => {
    if (!nativeShareID) return;
    let cancelled = false;
    void loadAndroidSharedFiles(nativeShareID)
      .then((files) => {
        if (!cancelled && files.length > 0) addFiles(files, false);
      })
      .catch((err) => {
        if (!cancelled) addToast(err instanceof Error ? err.message : "Could not load Android shared files.", "error");
      });
    return () => {
      cancelled = true;
    };
  }, [nativeShareID]);

  function setField<K extends keyof ComposeForm>(field: K, value: ComposeForm[K]) {
    setForm((current) => ({ ...current, [field]: value }));
  }

  function applyRecoveredContent(recovery: LocalComposeRecovery, baseForm = form) {
    setForm({
      ...baseForm,
      to: recovery.to,
      cc: recovery.cc,
      bcc: recovery.bcc,
      subject: recovery.subject,
      body: recovery.body,
      body_html: recovery.bodyHTML,
      from_identity_id: recovery.fromIdentityID || baseForm.from_identity_id
    });
    setShowCc(Boolean(recovery.cc));
    setShowBcc(Boolean(recovery.bcc));
    if (editorRef.current) {
      editorRef.current.innerHTML = safeRecoveredEditorHTML(recovery);
      setQuotedImagesHidden(hasParkedImages(editorRef.current));
      placeInitialCaret(editorRef.current);
    }
    setPendingRecovery(null);
    setEditorRevision((current) => current + 1);
  }

  function discardPendingRecovery() {
    clearComposeRecovery(userID, localComposeContext);
    setPendingRecovery(null);
  }

  function flushComposeRecovery() {
    if (!recoveryReady || pendingRecovery || recoverySensitive) return;
    const content = currentLocalComposeContent(form, editorRef.current);
    if (baselineRef.current && !composeContentEqual(content, baselineRef.current)) {
      saveComposeRecovery(userID, localComposeContext, content);
    }
  }

  function clearLocalComposeRecovery() {
    if (recoveryTimerRef.current !== null) window.clearTimeout(recoveryTimerRef.current);
    recoveryTimerRef.current = null;
    clearComposeRecovery(userID, localComposeContext);
    setDirty(false);
  }

  function discardCompose() {
    const changed = Boolean(pendingRecovery) || attachmentsPending || composeIsDirty(form, editorRef.current, baselineRef.current) ||
      composeAttachmentStateKey(form, attachments) !== baselineAttachmentStateRef.current;
    if (changed && !window.confirm("Discard this unsent message?")) return;
    clearLocalComposeRecovery();
    onCancel?.();
  }

  function minimizeCompose() {
    flushComposeRecovery();
    onMinimize?.();
  }

  function handleEditorInput() {
    setEditorRevision((current) => current + 1);
    setQuotedImagesHidden(editorRef.current !== null && hasParkedImages(editorRef.current));
  }

  function applyFormat(command: string, value?: string) {
    editorRef.current?.focus();
    document.execCommand(command, false, value);
    handleEditorInput();
  }

  // Attachments are kept as File objects until submit. Inline media also gets an
  // object URL immediately so the editor can render it before it becomes a CID.
  function addFiles(fileList: FileList | File[], inline = false) {
    const files = Array.from(fileList).filter((file) => file.size > 0 || file.name);
    if (files.length === 0) return;
    if (inline) {
      attachFiles(files, true);
      return;
    }
    const large = zipSupported() ? files.filter(isZipCandidate) : [];
    const direct = files.filter((file) => !large.includes(file));
    if (direct.length > 0) attachFiles(direct, false);
    if (large.length > 0) setZipOffer((current) => [...(current || []), ...large]);
  }

  function attachFiles(files: File[], inline: boolean) {
    const nextAttachments = files.map((file) => createComposeAttachment(file, inline));
    setAttachments((current) => [...current, ...nextAttachments]);
    if (inline) {
      nextAttachments.forEach((attachment) => insertInlineAttachment(attachment));
    }
  }

  // The reader's answer to the ZIP offer. Cancelling attaches none of the large
  // files: the reader picked them, but said no to both ways of sending them.
  async function answerZipOffer(answer: "zip" | "original" | "cancel") {
    const files = zipOffer || [];
    setZipOffer(null);
    if (files.length === 0 || answer === "cancel") return;
    if (answer === "original") {
      attachFiles(files, false);
      return;
    }
    const generation = attachmentGeneration.current;
    const pending = files.map((file) => ({ id: randomAttachmentID(), filename: zipArchiveName(file.name), size: file.size }));
    setZipping((current) => [...current, ...pending]);
    // One file at a time: each one is read twice and held compressed in memory
    // until it is attached, and a handful of large videos at once is a lot of it.
    for (const [index, file] of files.entries()) {
      if (attachmentGeneration.current !== generation) return;
      try {
        const archive = await zipFile(file);
        if (attachmentGeneration.current !== generation) return;
        if (archive.size <= file.size * (1 - ZIP_MIN_SAVING)) {
          attachFiles([archive], false);
        } else {
          attachFiles([file], false);
          addToast(`${file.name || "The file"} hardly gets smaller as a ZIP, so it was attached as it is.`);
        }
      } catch (err) {
        if (attachmentGeneration.current !== generation) return;
        attachFiles([file], false);
        addToast(`Could not zip ${file.name || "the file"} (${messageFromError(err)}). It was attached as it is.`, "error");
      } finally {
        if (attachmentGeneration.current === generation) {
          setZipping((current) => current.filter((item) => item.id !== pending[index].id));
        }
      }
    }
  }

  function insertInlineAttachment(attachment: ComposeAttachment) {
    const editor = editorRef.current;
    if (!editor || !attachment.objectURL) return;
    const media = document.createElement(attachment.file.type.startsWith("video/") ? "video" : "img");
    media.setAttribute("src", attachment.objectURL);
    media.setAttribute("data-compose-attachment-id", attachment.id);
    media.setAttribute("class", "compose-inline-media");
    media.setAttribute("alt", attachment.filename);
    if (media instanceof HTMLVideoElement) {
      media.controls = true;
      media.preload = "metadata";
    }
    const spacer = document.createElement("br");
    const fragment = document.createDocumentFragment();
    fragment.appendChild(media);
    fragment.appendChild(spacer);
    editor.focus();
    const selection = window.getSelection();
    const range = selection && selection.rangeCount > 0 ? selection.getRangeAt(0) : null;
    if (range && editor.contains(range.commonAncestorContainer)) {
      range.deleteContents();
      range.insertNode(fragment);
      range.setStartAfter(spacer);
      range.collapse(true);
      selection?.removeAllRanges();
      selection?.addRange(range);
    } else {
      editor.appendChild(fragment);
    }
  }

  function removeAttachment(id: string) {
    setAttachments((current) => {
      current.filter((attachment) => attachment.id === id).forEach((attachment) => {
        if (attachment.objectURL) URL.revokeObjectURL(attachment.objectURL);
      });
      return current.filter((attachment) => attachment.id !== id);
    });
    removeInlineAttachmentElement(editorRef.current, id);
  }

  function includeExistingAttachments() {
    setForm((current) => {
      const ids = new Set(current.include_attachment_ids || []);
      (current.available_attachments || []).forEach((attachment) => ids.add(attachment.id));
      return { ...current, include_attachment_ids: Array.from(ids) };
    });
  }

  function removeExistingAttachment(id: number) {
    setForm((current) => ({
      ...current,
      include_attachment_ids: (current.include_attachment_ids || []).filter((attachmentID) => attachmentID !== id)
    }));
  }

  function removeForwardAttachment() {
    setForm((current) => ({
      ...current,
      forward_attachment_message_id: 0,
      forward_attachment: undefined
    }));
  }

  async function resizePhotos() {
    if (resizing || !canResizePhotos) return;
    setResizing(true);
    try {
      const resized = await Promise.all(attachmentsRef.current.map(async (attachment) => {
        const file = await resizePhotoFile(attachment.file);
        if (!file) return attachment;
        if (attachment.objectURL) URL.revokeObjectURL(attachment.objectURL);
        return {
          ...attachment,
          file,
          filename: file.name,
          content_type: file.type || attachment.content_type,
          size: file.size,
          objectURL: attachment.inline ? URL.createObjectURL(file) : undefined
        };
      }));
      setAttachments(resized);
      syncInlineAttachmentObjectURLs(editorRef.current, resized);
    } catch {
      addToast("Could not resize photos.", "error");
    } finally {
      setResizing(false);
    }
  }

  function handleEditorPaste(event: ClipboardEvent<HTMLDivElement>) {
    const files = Array.from(event.clipboardData.files).filter((file) => isInlineMedia(file));
    if (files.length === 0) return;
    event.preventDefault();
    addFiles(files, true);
  }

  // Files can be dropped anywhere on the composer, not just on the text. Only a
  // drag carrying files is taken: text dragged inside the editor keeps moving
  // the way the browser moves it.
  function handleFileDragEnter(event: DragEvent<HTMLFormElement>) {
    if (!isFileDrag(event)) return;
    event.preventDefault();
    fileDragDepth.current += 1;
    setFileDragActive(true);
  }

  function handleFileDragOver(event: DragEvent<HTMLFormElement>) {
    if (!isFileDrag(event)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = sending ? "none" : "copy";
  }

  function handleFileDragLeave(event: DragEvent<HTMLFormElement>) {
    if (!isFileDrag(event)) return;
    fileDragDepth.current = Math.max(0, fileDragDepth.current - 1);
    if (fileDragDepth.current === 0) setFileDragActive(false);
  }

  function handleComposeDrop(event: DragEvent<HTMLFormElement>) {
    fileDragDepth.current = 0;
    setFileDragActive(false);
    const { files, folders } = droppedFiles(event.dataTransfer);
    if (files.length === 0 && folders === 0) return;
    event.preventDefault();
    if (sending) return;
    // A folder arrives as a file with a name and nothing that can be read, and
    // would only fail once the send tries to upload it.
    if (folders > 0) addToast(folders === 1 ? "Folders cannot be attached. Zip the folder first." : `${folders} folders cannot be attached. Zip them first.`, "error");
    if (files.length === 0) return;
    if (minimized) onMinimize?.();
    addFiles(files, false);
  }

  function saveCurrentTemplate() {
    const name = templateName.trim().slice(0, 80);
    if (!name) return;
    const content = currentLocalComposeContent(form, editorRef.current);
    const existing = templates.find((template) => template.name.toLowerCase() === name.toLowerCase());
    if (existing && !window.confirm(`Replace the template "${existing.name}"?`)) return;
    const template: LocalComposeTemplate = {
      id: existing?.id || randomTemplateID(),
      name,
      subject: content.subject,
      body: content.body,
      bodyHTML: content.bodyHTML,
      updatedAt: Date.now()
    };
    const next = [template, ...templates.filter((item) => item.id !== template.id)];
    if (!saveComposeTemplates(userID, next)) {
      addToast("Template is too large to save in this browser.", "error");
      return;
    }
    setTemplates(next.slice(0, 20));
    setTemplateName("");
    if (templateMenuRef.current) templateMenuRef.current.open = false;
    addToast(existing ? "Template updated." : "Template saved.");
  }

  function insertTemplate(template: LocalComposeTemplate) {
    const editor = editorRef.current;
    if (editor) insertComposeHTML(editor, safeTemplateHTML(template));
    if (!form.subject.trim() && template.subject.trim()) setField("subject", template.subject);
    handleEditorInput();
    if (templateMenuRef.current) templateMenuRef.current.open = false;
  }

  function deleteTemplate(template: LocalComposeTemplate) {
    if (!window.confirm(`Delete the template "${template.name}"?`)) return;
    const next = templates.filter((item) => item.id !== template.id);
    if (!saveComposeTemplates(userID, next)) {
      addToast("Could not update templates in this browser.", "error");
      return;
    }
    setTemplates(next);
  }

  /**
   * Ctrl+Enter (Cmd+Enter on a Mac) sends. On a reply it sends and archives,
   * which is what the shortcut is for: answering a message is usually the last
   * thing the reader wants to do with it, and the two-step version of that --
   * send, go back, archive -- is the thing being replaced.
   *
   * It goes through the form's own submit rather than calling submit() so the
   * keyboard path and the buttons run exactly the same code, including whatever
   * a security plugin puts in front of a send.
   */
  function handleComposeKeyDown(event: ReactKeyboardEvent<HTMLFormElement>) {
    if (!isSendChord(event)) return;
    event.preventDefault();
    if (event.repeat || sendInFlight.current || sending || savingDraft || resizing || attachmentsPending) return;
    archiveOnSend.current = canSendAndArchive;
    // The recipient fields see this keystroke first and hand over whatever they
    // were still holding -- a highlighted suggestion, a typed address -- which
    // reaches this form as a state update. The submit waits one tick for it,
    // because the send reads that state and not the DOM.
    window.setTimeout(() => formRef.current?.requestSubmit(), 0);
  }

  // Before sending, replace inline object URLs with cid: URLs and only upload
  // inline files that are still referenced in the edited body.
  async function submit(event: FormEvent) {
    event.preventDefault();
    if (sendInFlight.current) return;
    if (attachmentsPending) {
      addToast("Wait until the attachments are ready.", "error");
      return;
    }
    if (!composeSecurity.beginSubmit(formRef)) return;
    sendInFlight.current = true;
    const editor = editorRef.current;
    const preparedHTML = prepareComposeHTML(editor?.innerHTML || "", attachments);
    const uploadAttachments = attachments.filter((attachment) => !attachment.inline || preparedHTML.inlineIDs.has(attachment.id));
    const nextForm: ComposeForm = {
      ...form,
      from_identity_id: form.from_identity_id || primaryIdentity?.id || 0,
      body: composeTextFromHTML(preparedHTML.html),
      body_html: preparedHTML.html,
      attach_public_key: composeSecurity.attachPublicKey,
      archive_after_send: archiveOnSend.current && canSendAndArchive
    };
    let sent = false;
    let prepared: Awaited<ReturnType<typeof composeSecurity.prepareSubmitForm>> | null = null;
    const content = JSON.stringify([nextForm, composeSecurity.active, composeSecurity.encrypt, uploadAttachments.map((attachment) => [attachment.id, attachment.size])]);
    if (submissionRef.current.content !== content) submissionRef.current = { requestID: newRequestID(), content };
    const { requestID } = submissionRef.current;
    setSending(true);
    if (composeSecurity.active) {
      composeSecurity.setTransform({ active: true, phase: "plaintext", ciphertext: "" });
      await waitForFrame();
    }
    try {
      prepared = await composeSecurity.prepareSubmitForm(nextForm, uploadAttachments, (ciphertext) => {
        composeSecurity.setTransform({ active: true, phase: "ciphertext", ciphertext });
      });
      if (composeSecurity.active) await delay(520);
      const result = await api.send(csrf, prepared.form, prepared.attachments, { requestID });
      sent = true;
      clearLocalComposeRecovery();
      if (outboxID) await removeQueuedMail(userID, outboxID);
      // The move is reported rather than assumed: an account with no Archive
      // folder chosen, or a conversation already filed in one, sends the reply
      // and leaves the message where it is.
      //
      // A warning means SMTP accepted the message and something after that did
      // not: the mail went out, but this account's own copy of it did not get
      // filed. Reporting it as a plain success is how a user later finds a gap
      // in Sent with nothing to explain it, so the warning replaces the success
      // line rather than being dropped for it.
      if (result.warning) {
        addToast(`Message sent, but it could not be filed on the server: ${result.warning}`, "error");
      } else {
        addToast(result.archived_mailbox ? `Message sent and filed in ${result.archived_mailbox}.` : "Message sent.");
      }
      onSent({ archived: Boolean(result.archived_mailbox) });
    } catch (err) {
      if (sent) {
        // The message has gone; only its waiting copy could not be cleared up.
        addToast(messageFromError(err), "error");
      } else if (prepared && sendUnanswered(err)) {
        sent = await keepInOutbox(requestID, prepared.form, prepared.attachments);
      } else {
        // The next press of Send is the reader's answer to "it may have arrived".
        if (sendUnconfirmed(err)) submissionRef.current = { requestID: "", content: "" };
        addToast(messageFromError(err), "error");
      }
    } finally {
      sendInFlight.current = false;
      archiveOnSend.current = false;
      if (!sent) composeSecurity.setTransform({ active: false, phase: "plaintext", ciphertext: "" });
      setSending(false);
    }
  }

  /** keepInOutbox queues a message the server gave no answer to. It goes under the
   * name it was just sent with, because it may have arrived all the same. */
  async function keepInOutbox(requestID: string, prepared: ComposeForm, files: ComposeAttachmentUpload[]): Promise<boolean> {
    // The same rule as for the recovery copy: decrypted text is not written to
    // this device, and only the encrypted form of such a message is.
    if (recoverySensitive && !prepared.pgp_encrypted) {
      addToast("No connection. This message quotes encrypted mail, so it is not kept on this device. Leave it open and send it again once you are online.", "error");
      return false;
    }
    if (!(await enqueueMail(userID, { requestID, form: prepared, attachments: files, replaces: outboxID }))) {
      addToast("No connection, and this browser has no room for the message in the outbox. Leave it open and send it again once you are online.", "error");
      return false;
    }
    clearLocalComposeRecovery();
    addToast("The server could not be reached. Your message is in the outbox and goes out as soon as you are back online.");
    onSent({ archived: false });
    return true;
  }

  async function saveDraft() {
    if (attachmentsPending) return;
    const editor = editorRef.current;
    const preparedHTML = prepareComposeHTML(editor?.innerHTML || "", attachments);
    const uploadAttachments = attachments.filter((attachment) => !attachment.inline || preparedHTML.inlineIDs.has(attachment.id));
    const nextForm: ComposeForm = {
      ...form,
      from_identity_id: form.from_identity_id || primaryIdentity?.id || 0,
      body: composeTextFromHTML(preparedHTML.html),
      body_html: preparedHTML.html,
      attach_public_key: composeSecurity.attachPublicKey
    };
    const savedContent = currentLocalComposeContent(nextForm, editorRef.current);
    const savedAttachmentState = composeAttachmentStateKey(nextForm, attachments);
    setSavingDraft(true);
    try {
      const prepared = await composeSecurity.prepareSubmitForm(nextForm, uploadAttachments);
      const data = await api.saveDraft(csrf, prepared.form, prepared.attachments);
      baselineRef.current = savedContent;
      baselineAttachmentStateRef.current = savedAttachmentState;
      clearLocalComposeRecovery();
      setForm((current) => ({ ...current, draft_message_id: data.message_id }));
      addToast("Draft saved.");
    } catch (err) {
      addToast(messageFromError(err), "error");
    } finally {
      setSavingDraft(false);
    }
  }

  return (
    <form
      ref={formRef}
      className={`${inline ? "inline-reply" : "compose-window"}${minimized ? " minimized" : ""}`}
      onSubmit={submit}
      onKeyDown={handleComposeKeyDown}
      onDragEnter={handleFileDragEnter}
      onDragOver={handleFileDragOver}
      onDragLeave={handleFileDragLeave}
      onDrop={handleComposeDrop}
    >
      {!inline ? (
        <div className="compose-head">
          <span className="compose-head-title">
            <LogoMark className="compose-head-mark" />
            <span>New Message</span>
          </span>
          <div className="compose-head-actions">
            {onMinimize ? (
              <button className="ghost" type="button" title={minimized ? "Restore" : "Minimize"} onClick={minimizeCompose}>
                <Icon name={minimized ? "edit" : "minimize"} />
              </button>
            ) : null}
            <button className="ghost" type="button" title="Discard and close" onClick={discardCompose}>
              <Icon name="close" />
            </button>
          </div>
        </div>
      ) : null}
      <div className="compose-scroll-region">
        {!reachable && !(recoverySensitive && !composeSecurity.encrypt) ? (
          <div className="compose-offline-note" role="status">
            <Icon name="offline" />
            <span>You are offline. A message you send waits in the outbox until you are back online.</span>
          </div>
        ) : null}
        {pendingRecovery ? (
          <div className="compose-recovery-banner" role="status">
            <Icon name="draft" />
            <span>
              <strong>Unsent changes found</strong>
              <small>{formatRecoveryTime(pendingRecovery.updatedAt)}</small>
            </span>
            <button className="secondary" type="button" onClick={() => applyRecoveredContent(pendingRecovery)}>Restore</button>
            <button className="ghost" type="button" title="Discard recovered changes" aria-label="Discard recovered changes" onClick={discardPendingRecovery}>
              <Icon name="delete" />
            </button>
          </div>
        ) : null}
        {!inline ? (
          <div className="compose-fields">
            <div className="compose-line">
              <span>From</span>
              {identities.length > 1 ? (
                <select
                  value={form.from_identity_id || primaryIdentity?.id || 0}
                  onChange={(event) => setField("from_identity_id", Number(event.target.value))}
                >
                  {identities.map((identity) => (
                    <option key={identity.id} value={identity.id}>
                      {identity.header || identity.email}
                    </option>
                  ))}
                </select>
              ) : (
                <strong>{identities[0]?.header || composeFrom}</strong>
              )}
            </div>
            <div className="compose-line">
              <span>To</span>
              <RecipientInput value={form.to} onChange={(value) => setField("to", value)} required />
              <button className="ghost text-link" type="button" onClick={() => setShowCc((value) => !value)}>Cc</button>
              <button className="ghost text-link" type="button" onClick={() => setShowBcc((value) => !value)}>Bcc</button>
            </div>
            {showCc ? (
              <div className="compose-line">
                <span>Cc</span>
                <RecipientInput value={form.cc} onChange={(value) => setField("cc", value)} />
              </div>
            ) : null}
            {showBcc ? (
              <div className="compose-line">
                <span>Bcc</span>
                <RecipientInput value={form.bcc} onChange={(value) => setField("bcc", value)} />
              </div>
            ) : null}
            <div className="compose-line">
              <span>Subject</span>
              <input
                aria-label="Subject"
                value={form.subject}
                onChange={(event) => setField("subject", event.target.value)}
                spellCheck
                required
              />
            </div>
          </div>
        ) : (
          <div className="inline-reply-meta">
            {identities.length > 1 ? (
              <div className="inline-reply-from">
                <span>From</span>
                <select
                  value={form.from_identity_id || primaryIdentity?.id || 0}
                  onChange={(event) => setField("from_identity_id", Number(event.target.value))}
                >
                  {identities.map((identity) => (
                    <option key={identity.id} value={identity.id}>
                      {identity.header || identity.email}
                    </option>
                  ))}
                </select>
              </div>
            ) : null}
            <div className="inline-reply-to">
              <span>To</span>
              <strong>{form.to}</strong>
            </div>
            <div className="inline-reply-actions">
              <button className="ghost text-link" type="button" onClick={() => setShowCc((value) => !value)}>Cc</button>
              <button className="ghost text-link" type="button" onClick={() => setShowBcc((value) => !value)}>Bcc</button>
              <button className="ghost inline-close" type="button" title="Discard reply" onClick={discardCompose}>
                <Icon name="close" />
              </button>
            </div>
          </div>
        )}
        {inline && showCc ? (
          <div className="inline-reply-field">
            <span>Cc</span>
            <RecipientInput value={form.cc} onChange={(value) => setField("cc", value)} />
          </div>
        ) : null}
        {inline && showBcc ? (
          <div className="inline-reply-field">
            <span>Bcc</span>
            <RecipientInput value={form.bcc} onChange={(value) => setField("bcc", value)} />
          </div>
        ) : null}
        <div
          className={`compose-body ${composeSecurity.transform.active ? `pgp-transforming pgp-transform-${composeSecurity.transform.phase}` : ""}`}
        >
          <div
            ref={editorRef}
            className="compose-editor"
            contentEditable={!sending}
            data-placeholder="Write a message"
            onInput={handleEditorInput}
            onPaste={handleEditorPaste}
            spellCheck
            suppressContentEditableWarning
          />
          {composeSecurity.transform.active ? (
            <pre className="compose-pgp-ciphertext" aria-hidden="true">
              {composeSecurity.transform.ciphertext || "Preparing PGP message..."}
            </pre>
          ) : null}
        </div>
        {quotedImagesHidden ? (
          <p className="compose-quoted-images-note">Images in the quoted message are not loaded here. They stay in the message you send.</p>
        ) : null}
        {attachments.length > 0 || zipping.length > 0 || includedExistingAttachments.length > 0 || forwardedMessageAttachment || remainingExistingAttachmentCount > 0 || hasAttachmentWarning ? (
          <div className="compose-attachments" aria-live="polite">
            {remainingExistingAttachmentCount > 0 ? (
              <button className="compose-existing-attachment-link ghost text-link" type="button" onClick={includeExistingAttachments}>
                <Icon name="attach_file" />
                Include previous {remainingExistingAttachmentCount === 1 ? "attachment" : "attachments"}
              </button>
            ) : null}
            {includedExistingAttachments.length > 0 || attachments.length > 0 || zipping.length > 0 ? (
              <div className="compose-attachment-list">
                {includedExistingAttachments.map((attachment) => (
                  <div className="compose-attachment compose-attachment-existing" key={`existing-${attachment.id}`}>
                    <Icon name="attach_file" />
                    <span>
                      <strong>{composeExistingAttachmentName(attachment)}</strong>
                      <small>Previous attachment - {formatBytes(attachment.size)}</small>
                    </span>
                    <button className="ghost" type="button" title="Remove attachment" onClick={() => removeExistingAttachment(attachment.id)}>
                      <Icon name="close" />
                    </button>
                  </div>
                ))}
                {forwardedMessageAttachment ? (
                  <div className="compose-attachment compose-attachment-existing" key="forwarded-message">
                    <Icon name="file_text" />
                    <span>
                      <strong>{composeExistingAttachmentName(forwardedMessageAttachment)}</strong>
                      <small>Original message - {formatBytes(forwardedMessageAttachment.size)}</small>
                    </span>
                    <button className="ghost" type="button" title="Remove attachment" onClick={removeForwardAttachment}>
                      <Icon name="close" />
                    </button>
                  </div>
                ) : null}
                {attachments.map((attachment) => (
                  <div className="compose-attachment" key={attachment.id}>
                    <Icon name={attachment.inline ? "image" : "attach_file"} />
                    <span>
                      <strong>{attachment.filename}</strong>
                      <small>{attachment.inline ? "Inline media" : "Attachment"} - {formatBytes(attachment.size)}</small>
                    </span>
                    <button className="ghost" type="button" title="Remove attachment" onClick={() => removeAttachment(attachment.id)}>
                      <Icon name="close" />
                    </button>
                  </div>
                ))}
                {zipping.map((item) => (
                  <div className="compose-attachment compose-attachment-pending" key={item.id} aria-busy="true">
                    <Icon name="file_zip" />
                    <span>
                      <strong>{item.filename}</strong>
                      <small>Zipping {formatBytes(item.size)}...</small>
                    </span>
                  </div>
                ))}
              </div>
            ) : null}
            {hasAttachmentWarning ? (
              <div className="compose-attachment-warning">
                <Icon name="report" />
                <span>Attachments total {formatBytes(totalAttachmentBytes)}. Many providers reject messages over 20 MB.</span>
                {canResizePhotos ? (
                  <button className="ghost text-link" type="button" disabled={resizing} onClick={resizePhotos}>
                    {resizing ? "Resizing..." : "Resize photos"}
                  </button>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : null}
      </div>
      <div className="compose-format" aria-label="Formatting">
        <button type="button" title="Bold" onClick={() => applyFormat("bold")}>B</button>
        <button type="button" title="Italic" onClick={() => applyFormat("italic")}><em>I</em></button>
        <button type="button" title="Underline" onClick={() => applyFormat("underline")}><u>U</u></button>
        <button type="button" title="Text color" onClick={() => applyFormat("foreColor", "#c46b44")}>
          <Icon name="format_color_text" />
        </button>
        <button type="button" title="Bulleted list" onClick={() => applyFormat("insertUnorderedList")}>
          <Icon name="format_list_bulleted" />
        </button>
        <button type="button" title="Numbered list" onClick={() => applyFormat("insertOrderedList")}>
          <Icon name="format_list_numbered" />
        </button>
        <button type="button" title="Quote" onClick={() => applyFormat("formatBlock", "blockquote")}>
          <Icon name="format_quote" />
        </button>
        <details className="compose-template-menu" ref={templateMenuRef}>
          <summary title="Templates" aria-label="Templates">
            <Icon name="bookmark" />
          </summary>
          <div className="compose-template-panel" aria-label="Templates">
            {templates.map((template) => (
              <div className="compose-template-row" key={template.id}>
                <button type="button" title={`Insert ${template.name}`} onClick={() => insertTemplate(template)}>
                  <span>{template.name}</span>
                </button>
                <button type="button" title={`Delete ${template.name}`} aria-label={`Delete ${template.name}`} onClick={() => deleteTemplate(template)}>
                  <Icon name="delete" />
                </button>
              </div>
            ))}
            <div className="compose-template-save-row">
              <input
                value={templateName}
                maxLength={80}
                placeholder="Template name"
                aria-label="Template name"
                onChange={(event) => setTemplateName(event.target.value)}
                onKeyDown={(event) => {
                  if (event.key !== "Enter") return;
                  event.preventDefault();
                  saveCurrentTemplate();
                }}
              />
              <button type="button" title="Save template" aria-label="Save template" disabled={!templateName.trim()} onClick={saveCurrentTemplate}>
                <Icon name="add" />
              </button>
            </div>
          </div>
        </details>
      </div>
      <input
        ref={attachmentInputRef}
        className="compose-file-input"
        type="file"
        multiple
        onChange={(event) => {
          if (event.currentTarget.files) addFiles(event.currentTarget.files, false);
          event.currentTarget.value = "";
        }}
      />
      <input
        ref={inlineMediaInputRef}
        className="compose-file-input"
        type="file"
        accept="image/*,video/*"
        multiple
        onChange={(event) => {
          if (event.currentTarget.files) addFiles(event.currentTarget.files, true);
          event.currentTarget.value = "";
        }}
      />
      {composeSecurity.renderSendChoice(formRef)}
      {fileDragActive ? (
        <div className="compose-drop-overlay" aria-hidden="true">
          <Icon name="attach_file" />
          <strong>Drop files to attach</strong>
          {zipSupported() ? <small>Files over {formatBytes(ZIP_OFFER_BYTES)} can be zipped first</small> : null}
        </div>
      ) : null}
      {zipOffer && zipOffer.length > 0 ? (
        <ZipOfferDialog files={zipOffer} onAnswer={(answer) => void answerZipOffer(answer)} />
      ) : null}
      <div className="compose-sendbar">
        <div className="compose-send-actions">
          <button
            className="send-button"
            title={canSendAndArchive ? "Send this reply and leave the message it answers where it is" : "Send this message (Ctrl+Enter)"}
            disabled={sending || savingDraft || resizing || attachmentsPending}
            onClick={() => { archiveOnSend.current = false; }}
          >
            <Icon name="send" />
            {composeSecurity.sendButtonLabel(sending)}
          </button>
          {/* Answering a message is usually the last thing a reader wants to do
              with it, but not always, so the two outcomes are two buttons rather
              than one button and a rule. Only a reply has something to file. */}
          {canSendAndArchive ? (
            <button
              className="send-archive-button"
              title="Send this reply and file the message it answers (Ctrl+Enter)"
              disabled={sending || savingDraft || resizing || attachmentsPending}
              onClick={() => { archiveOnSend.current = true; }}
            >
              <Icon name="archive" />
              <span>Send &amp; archive</span>
            </button>
          ) : null}
          <button className="secondary save-draft-button" type="button" title="Save draft" aria-label={savingDraft ? "Saving draft" : "Save draft"} disabled={sending || savingDraft || resizing || attachmentsPending} onClick={() => void saveDraft()}>
            <Icon name="draft" />
            <span>{savingDraft ? "Saving..." : "Save draft"}</span>
          </button>
          <div className="compose-lower-tools" aria-label="Message tools">
            {composeSecurity.renderControls({ attachmentInputRef, inlineMediaInputRef })}
          </div>
        </div>
        <button className="ghost" type="button" title="Discard" onClick={discardCompose}>
          <Icon name="delete" />
        </button>
      </div>
    </form>
  );
}

/** Asks whether attachments over ZIP_OFFER_BYTES should be zipped first. */
function ZipOfferDialog({ files, onAnswer }: { files: File[]; onAnswer: (answer: "zip" | "original" | "cancel") => void }) {
  const zipButtonRef = useRef<HTMLButtonElement | null>(null);
  useEffect(() => {
    zipButtonRef.current?.focus();
  }, []);
  const single = files.length === 1 ? files[0] : null;
  return (
    <div
      className="compose-zip-offer"
      role="alertdialog"
      aria-modal="true"
      aria-labelledby="compose-zip-offer-title"
      onKeyDown={(event) => {
        // Escape belongs to this question while it is open; the composer behind
        // it must not read it as anything else.
        if (event.key === "Tab") {
          // The composer behind the question is covered; focus must not wander
          // into fields the reader cannot see.
          const buttons = Array.from(event.currentTarget.querySelectorAll("button"));
          if (buttons.length === 0) return;
          const index = buttons.indexOf(document.activeElement as HTMLButtonElement);
          const next = event.shiftKey ? (index <= 0 ? buttons.length - 1 : index - 1) : (index + 1) % buttons.length;
          event.preventDefault();
          buttons[next].focus();
          return;
        }
        if (event.key !== "Escape") return;
        event.preventDefault();
        event.stopPropagation();
        onAnswer("cancel");
      }}
    >
      <div className="compose-zip-offer-card">
        <Icon name="file_zip" />
        <div className="compose-zip-offer-text">
          <strong id="compose-zip-offer-title">
            {single
              ? `${single.name || "This file"} is ${formatBytes(single.size)}. Zip it before attaching?`
              : `${files.length} files are larger than ${formatBytes(ZIP_OFFER_BYTES)}. Zip them before attaching?`}
          </strong>
          {single ? null : (
            <ul>
              {files.map((file, index) => (
                <li key={`${file.name}-${index}`}>
                  <span>{file.name || "Attachment"}</span>
                  <small>{formatBytes(file.size)}</small>
                </li>
              ))}
            </ul>
          )}
          <small>Each file becomes its own ZIP. Photos and videos barely shrink; a file a ZIP does not make smaller is attached as it is.</small>
        </div>
        <div className="compose-zip-offer-actions">
          <button ref={zipButtonRef} type="button" onClick={() => onAnswer("zip")}>
            <Icon name="file_zip" />
            Zip
          </button>
          <button className="secondary" type="button" onClick={() => onAnswer("original")}>Attach as is</button>
          <button className="ghost" type="button" onClick={() => onAnswer("cancel")}>Cancel</button>
        </div>
      </div>
    </div>
  );
}

// droppedFiles separates the files of a drop from the folders in it. Only the
// items list can tell them apart, and only while the drop event is running.
function droppedFiles(transfer: DataTransfer): { files: File[]; folders: number } {
  const files = Array.from(transfer.files);
  const items = Array.from(transfer.items || []).filter((item) => item.kind === "file");
  if (items.length !== files.length) return { files, folders: 0 };
  const kept: File[] = [];
  let folders = 0;
  items.forEach((item, index) => {
    if (item.webkitGetAsEntry?.()?.isDirectory) folders += 1;
    else kept.push(files[index]);
  });
  return { files: kept, folders };
}

function isFileDrag(event: DragEvent<HTMLElement>): boolean {
  return Array.from(event.dataTransfer?.types || []).includes("Files");
}

function isZipCandidate(file: File): boolean {
  if (file.size <= ZIP_OFFER_BYTES || file.size > ZIP_MAX_BYTES) return false;
  const name = (file.name || "").toLowerCase();
  const extension = name.includes(".") ? name.slice(name.lastIndexOf(".") + 1) : "";
  if (ARCHIVE_EXTENSIONS.has(extension)) return false;
  return file.type !== "application/zip" && file.type !== "application/x-zip-compressed";
}

function composeExistingAttachmentName(attachment: ComposeExistingAttachment): string {
  return attachment.filename || attachment.content_type || "Attachment";
}

function createComposeAttachment(file: File, inline: boolean): ComposeAttachment {
  const id = randomAttachmentID();
  const safeID = id.replace(/[^a-zA-Z0-9]/g, "_");
  return {
    id,
    field: `attachment_${safeID}`,
    filename: file.name || "attachment",
    content_type: file.type || "application/octet-stream",
    content_id: `rolltop-${safeID}@compose.local`,
    inline,
    size: file.size,
    file,
    objectURL: inline ? URL.createObjectURL(file) : undefined
  };
}

function randomAttachmentID(): string {
  if (typeof crypto !== "undefined" && "randomUUID" in crypto) {
    return crypto.randomUUID();
  }
  return `${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

// Convert editor-only inline media markers into MIME Content-ID references that
// the backend can package into the outgoing message, and give the line breaks
// the editor only renders (see convertTextNewlinesToBreaks) the markup every
// other mail client needs to render them too.
function prepareComposeHTML(html: string, attachments: ComposeAttachment[]): { html: string; inlineIDs: Set<string> } {
  const template = document.createElement("template");
  template.innerHTML = html;
  restoreQuotedRemoteContent(template.content);
  convertTextNewlinesToBreaks(template.content);
  template.content.querySelectorAll<HTMLElement>("[data-compose-caret-start]").forEach((node) => {
    node.removeAttribute("data-compose-caret-start");
  });
  const byID = new Map(attachments.map((attachment) => [attachment.id, attachment]));
  const inlineIDs = new Set<string>();
  template.content.querySelectorAll<HTMLElement>("[data-compose-attachment-id]").forEach((node) => {
    const id = node.dataset.composeAttachmentId || "";
    const attachment = byID.get(id);
    if (!attachment || !attachment.inline) return;
    inlineIDs.add(id);
    node.removeAttribute("data-compose-attachment-id");
    node.classList.remove("compose-inline-media");
    if (node instanceof HTMLImageElement || node instanceof HTMLVideoElement) {
      node.setAttribute("src", `cid:${attachment.content_id}`);
    }
  });
  return { html: template.innerHTML, inlineIDs };
}

// Everything that is written into the editor passes here: sanitized, and with
// the pictures of quoted mail parked so that answering a message fetches none.
function composeEditorContent(html: string): HTMLTemplateElement {
  const template = editorSafeContent(html);
  parkQuotedRemoteContent(template.content);
  return template;
}

function initialEditorHTML(initial: ComposeForm): string {
  const html = initial.body_html || textToHTML(initial.body);
  if (!isForwardDraft(initial)) return html;
  return `<div data-compose-caret-start="true"><br></div>${stripLeadingBreaks(html)}`;
}

function composeLocalContext(context: string, initial: ComposeForm, inline: boolean): string {
  const query = context.replace(/^\?/, "").trim();
  const params = new URLSearchParams(query);
  for (const key of ["outbox", "draft", "reply", "reply_all", "forward", "forward_attachment", "android_share"]) {
    const value = params.get(key);
    if (value) return `${key}:${value}`;
  }
  if (initial.draft_message_id > 0) return `draft:${initial.draft_message_id}`;
  if (initial.in_reply_to_id > 0) return `${inline ? "inline-reply" : "reply"}:${initial.in_reply_to_id}`;
  return query && query !== "new" ? `prefill:${query}` : "new";
}

function explicitServerComposeContext(context: string, initial: ComposeForm): boolean {
  if (initial.draft_message_id > 0 || initial.in_reply_to_id > 0) return true;
  const params = new URLSearchParams(context.replace(/^\?/, ""));
  return ["outbox", "draft", "reply", "reply_all", "forward", "forward_attachment"].some((key) => params.has(key));
}

function localComposeContent(form: ComposeForm, html: string): LocalComposeContent {
  const safeHTML = recoverableEditorHTML(html);
  return {
    to: form.to.trim(),
    cc: form.cc.trim(),
    bcc: form.bcc.trim(),
    subject: form.subject,
    body: composeTextFromHTML(safeHTML),
    bodyHTML: safeHTML,
    fromIdentityID: form.from_identity_id || 0
  };
}

function currentLocalComposeContent(form: ComposeForm, editor: HTMLDivElement | null): LocalComposeContent {
  return localComposeContent(form, editor?.innerHTML || form.body_html || textToHTML(form.body));
}

function recoveryContent(recovery: LocalComposeRecovery): LocalComposeContent {
  return {
    to: recovery.to,
    cc: recovery.cc,
    bcc: recovery.bcc,
    subject: recovery.subject,
    body: composeTextFromHTML(recovery.bodyHTML || textToHTML(recovery.body)),
    bodyHTML: recoverableEditorHTML(recovery.bodyHTML || textToHTML(recovery.body)),
    fromIdentityID: recovery.fromIdentityID
  };
}

function recoverableEditorHTML(html: string): string {
  const template = composeEditorContent(html);
  template.content.querySelectorAll<HTMLElement>("[data-compose-attachment-id]").forEach((node) => {
    const next = node.nextSibling;
    node.remove();
    if (next instanceof HTMLBRElement) next.remove();
  });
  template.content.querySelectorAll<HTMLElement>("[data-compose-caret-start]").forEach((node) => node.removeAttribute("data-compose-caret-start"));
  template.content.querySelectorAll<HTMLElement>("[src^='blob:']").forEach((node) => node.remove());
  return template.innerHTML;
}

function safeRecoveredEditorHTML(recovery: LocalComposeRecovery): string {
  return recoverableEditorHTML(recovery.bodyHTML || textToHTML(recovery.body));
}

function safeTemplateHTML(template: LocalComposeTemplate): string {
  return recoverableEditorHTML(template.bodyHTML || textToHTML(template.body));
}

function composeIsDirty(form: ComposeForm, editor: HTMLDivElement | null, baseline: LocalComposeContent | null): boolean {
  return baseline ? !composeContentEqual(currentLocalComposeContent(form, editor), baseline) : false;
}

function composeAttachmentStateKey(form: ComposeForm, attachments: ComposeAttachment[]): string {
  const existing = [...(form.include_attachment_ids || [])].filter((id) => id > 0).sort((left, right) => left - right);
  const uploads = attachments.map((attachment) => [
    attachment.id,
    attachment.filename,
    attachment.size,
    attachment.file.lastModified,
    attachment.inline ? 1 : 0
  ]);
  return JSON.stringify({ existing, forward: form.forward_attachment_message_id || 0, uploads });
}

function insertComposeHTML(editor: HTMLDivElement, html: string) {
  const selection = window.getSelection();
  const range = selection && selection.rangeCount > 0 ? selection.getRangeAt(0) : null;
  const fragment = document.createRange().createContextualFragment(html);
  if (range && editor.contains(range.commonAncestorContainer)) {
    range.deleteContents();
    const last = fragment.lastChild;
    range.insertNode(fragment);
    if (last) {
      range.setStartAfter(last);
      range.collapse(true);
      selection?.removeAllRanges();
      selection?.addRange(range);
    }
  } else {
    editor.appendChild(fragment);
  }
  editor.focus();
}

function randomTemplateID(): string {
  if (typeof crypto !== "undefined" && "randomUUID" in crypto) return crypto.randomUUID();
  return `template-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

function formatRecoveryTime(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "Saved locally";
  return new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }).format(new Date(value));
}

function isForwardDraft(initial: ComposeForm): boolean {
  const subject = initial.subject.trim().toLowerCase();
  if (subject.startsWith("fwd:") || subject.startsWith("fw:")) return true;
  const body = `${initial.body_html}\n${initial.body}`.toLowerCase();
  return body.includes("rolltop-forwarded-body") || body.includes("forwarded message");
}

function stripLeadingBreaks(html: string): string {
  return html.replace(/^(?:\s|<br\s*\/?>|<div><br><\/div>|<p><br><\/p>)+/i, "");
}

/**
 * placeInitialCaret puts the caret where the answer goes. A forward carries an
 * explicit marker above the quoted original; a reply has no marker, because the
 * server already leaves the blank line, so the caret goes to the start of the
 * body. Both focus without scrolling: a popover must not yank the page, and the
 * thread view scrolls its own composer into view.
 */
/** restoreComposeAttachment takes a file back out of the outbox. It keeps the
 * Content-ID the message's text refers to. */
function restoreComposeAttachment(upload: ComposeAttachmentUpload): ComposeAttachment {
  return { ...upload, id: randomAttachmentID(), objectURL: upload.inline ? URL.createObjectURL(upload.file) : undefined };
}

/** connectInlineMedia undoes what prepareComposeHTML did to inline pictures. */
function connectInlineMedia(root: ParentNode, attachments: ComposeAttachment[]) {
  root.querySelectorAll<HTMLElement>("img[src^='cid:'], video[src^='cid:']").forEach((node) => {
    const contentID = (node.getAttribute("src") || "").slice("cid:".length);
    const attachment = attachments.find((candidate) => candidate.inline && candidate.content_id === contentID);
    if (!attachment?.objectURL) return;
    node.setAttribute("src", attachment.objectURL);
    node.setAttribute("data-compose-attachment-id", attachment.id);
    node.classList.add("compose-inline-media");
  });
}

function placeInitialCaret(editor: HTMLDivElement, focusWithoutMarker = false) {
  const marker = editor.querySelector<HTMLElement>("[data-compose-caret-start]");
  if (!marker && !focusWithoutMarker) return;
  editor.focus({ preventScroll: true });
  const range = document.createRange();
  range.selectNodeContents(marker || editor);
  range.collapse(true);
  const selection = window.getSelection();
  selection?.removeAllRanges();
  selection?.addRange(range);
}

function removeInlineAttachmentElement(editor: HTMLDivElement | null, id: string) {
  if (!editor) return;
  editor.querySelectorAll<HTMLElement>("[data-compose-attachment-id]").forEach((node) => {
    if (node.dataset.composeAttachmentId !== id) return;
    const next = node.nextSibling;
    node.remove();
    if (next instanceof HTMLBRElement) next.remove();
  });
}

function syncInlineAttachmentObjectURLs(editor: HTMLDivElement | null, attachments: ComposeAttachment[]) {
  if (!editor) return;
  const byID = new Map(attachments.map((attachment) => [attachment.id, attachment]));
  editor.querySelectorAll<HTMLElement>("[data-compose-attachment-id]").forEach((node) => {
    const attachment = byID.get(node.dataset.composeAttachmentId || "");
    if (!attachment?.objectURL) return;
    if (node instanceof HTMLImageElement || node instanceof HTMLVideoElement) {
      node.setAttribute("src", attachment.objectURL);
    }
  });
}

function revokeAttachmentObjectURLs(attachments: ComposeAttachment[]) {
  attachments.forEach((attachment) => {
    if (attachment.objectURL) URL.revokeObjectURL(attachment.objectURL);
  });
}

function isInlineMedia(file: File): boolean {
  return file.type.startsWith("image/") || file.type.startsWith("video/");
}

function isResizablePhoto(file: File): boolean {
  return file.type === "image/jpeg" || file.type === "image/png" || file.type === "image/webp";
}

// Client-side photo resizing is opportunistic: if the resized JPEG is not
// smaller, keep the original file so image quality is not degraded for no gain.
async function resizePhotoFile(file: File): Promise<File | null> {
  if (!isResizablePhoto(file)) return null;
  const image = await loadImage(file);
  const largestEdge = Math.max(image.naturalWidth, image.naturalHeight);
  if (largestEdge <= 0) return null;
  const scale = Math.min(1, RESIZE_PHOTO_MAX_EDGE / largestEdge);
  const width = Math.max(1, Math.round(image.naturalWidth * scale));
  const height = Math.max(1, Math.round(image.naturalHeight * scale));
  const canvas = document.createElement("canvas");
  canvas.width = width;
  canvas.height = height;
  const context = canvas.getContext("2d");
  if (!context) return null;
  context.fillStyle = "#fff";
  context.fillRect(0, 0, width, height);
  context.drawImage(image, 0, 0, width, height);
  const blob = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, "image/jpeg", RESIZE_PHOTO_QUALITY));
  if (!blob || blob.size >= file.size) return null;
  return new File([blob], photoFilename(file.name), { type: "image/jpeg", lastModified: Date.now() });
}

function loadImage(file: File): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const url = URL.createObjectURL(file);
    const image = new Image();
    image.onload = () => {
      URL.revokeObjectURL(url);
      resolve(image);
    };
    image.onerror = () => {
      URL.revokeObjectURL(url);
      reject(new Error("image load failed"));
    };
    image.src = url;
  });
}

function photoFilename(filename: string): string {
  const trimmed = filename.trim() || "photo";
  return trimmed.replace(/\.[^.]*$/, "") + ".jpg";
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}


function recipientEmailAddresses(values: string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  values.flatMap(parseRecipientList).forEach((recipient) => {
    if (!recipient.valid || seen.has(recipient.emailKey)) return;
    seen.add(recipient.emailKey);
    out.push(recipient.email);
  });
  return out;
}

type RecipientToken = {
  raw: string;
  name: string;
  email: string;
  emailKey: string;
  valid: boolean;
};

type RecipientSuggestion = {
  key: string;
  name: string;
  email: string;
  iconURL: string;
  source: "rolltop" | "android";
};

function RecipientInput({
  value,
  required = false,
  onChange
}: {
  value: string;
  required?: boolean;
  onChange: (value: string) => void;
}) {
  const [inputValue, setInputValue] = useState("");
  const [rolltopSuggestions, setRolltopSuggestions] = useState<ContactAutocomplete[]>([]);
  const [nativeSuggestions, setNativeSuggestions] = useState<NativeContactEmail[]>([]);
  const [nativeAccess, setNativeAccess] = useState<AndroidContactAccess | "unknown">("unknown");
  const [focused, setFocused] = useState(false);
  const [activeSuggestion, setActiveSuggestion] = useState(0);
  const [pickingAndroidContact, setPickingAndroidContact] = useState(false);
  const [requestingNativeAccess, setRequestingNativeAccess] = useState(false);
  const inputRef = useRef<HTMLInputElement | null>(null);
  const recipients = useMemo(() => dedupeRecipients(parseRecipientList(value)), [value]);
  const query = inputValue.trim();
  const nativeAvailable = androidNativeAvailable();
  const suggestions = useMemo(
    () => {
      const selected = new Set(recipients.map((recipient) => recipient.emailKey).filter(Boolean));
      return mergeRecipientSuggestions(rolltopSuggestions, nativeSuggestions).filter((suggestion) => !selected.has(suggestion.email.trim().toLowerCase()));
    },
    [recipients, rolltopSuggestions, nativeSuggestions]
  );

  useEffect(() => {
    let cancelled = false;
    if (!focused) {
      setRolltopSuggestions([]);
      setNativeSuggestions([]);
      return;
    }
    const timer = window.setTimeout(() => {
      api.contactAutocomplete(query).then((data) => {
        if (!cancelled) setRolltopSuggestions(data.contacts || []);
      }).catch(() => {
        if (!cancelled) setRolltopSuggestions([]);
      });
      if (query.length >= 2 && nativeAvailable && nativeAccess !== "denied") {
        androidContactSuggestions(query).then((data) => {
          if (cancelled) return;
          setNativeAccess(data.access);
          setNativeSuggestions(data.contacts);
        }).catch(() => {
          if (!cancelled) setNativeSuggestions([]);
        });
      } else {
        setNativeSuggestions([]);
      }
    }, 120);
    return () => {
      window.clearTimeout(timer);
      cancelled = true;
    };
  }, [focused, nativeAccess, nativeAvailable, query]);

  useEffect(() => {
    setActiveSuggestion(0);
  }, [query, suggestions.length]);

  useEffect(() => {
    const invalid = recipients.some((recipient) => !recipient.valid);
    const pending = inputValue.trim();
    const pendingRecipients = pending ? parseRecipientList(pending) : [];
    const pendingInvalid = pending !== "" && (pendingRecipients.length === 0 || pendingRecipients.some((recipient) => !recipient.valid));
    inputRef.current?.setCustomValidity(invalid || pendingInvalid ? "Enter a valid email address." : "");
  }, [inputValue, recipients]);

  useEffect(() => {
    const normalized = serializeRecipients(recipients);
    if (normalized !== value) onChange(normalized);
  }, [recipients, value]);

  function commitRecipients(raw: string) {
    const additions = parseRecipientList(raw);
    if (additions.length === 0) return;
    const next = dedupeRecipients([...recipients, ...additions]);
    onChange(serializeRecipients(next));
    setInputValue("");
    setRolltopSuggestions([]);
    setNativeSuggestions([]);
  }

  function removeRecipient(index: number) {
    onChange(serializeRecipients(recipients.filter((_, recipientIndex) => recipientIndex !== index)));
    window.requestAnimationFrame(() => inputRef.current?.focus());
  }

  function choose(contact: RecipientSuggestion) {
    commitRecipients(formatNativeRecipient(contact.name, contact.email));
    setFocused(true);
    window.requestAnimationFrame(() => inputRef.current?.focus());
  }

  function handleRecipientKeyDown(event: ReactKeyboardEvent<HTMLInputElement>) {
    // The send chord belongs to the composer, but this field is holding state
    // the send is about to read, so it hands that over on the way past rather
    // than letting the keystroke leave it behind. A highlighted suggestion is
    // what the user means by that address; the raw text is the fallback. The
    // event is left to bubble either way, and the form sends a tick later.
    if (isSendChord(event)) {
      const highlighted = suggestions[activeSuggestion];
      if (highlighted) choose(highlighted);
      else if (inputValue.trim()) commitRecipients(inputValue);
      return;
    }
    if (event.key === "ArrowDown" && suggestions.length > 0) {
      event.preventDefault();
      setActiveSuggestion((current) => (current + 1) % suggestions.length);
      return;
    }
    if (event.key === "ArrowUp" && suggestions.length > 0) {
      event.preventDefault();
      setActiveSuggestion((current) => (current - 1 + suggestions.length) % suggestions.length);
      return;
    }
    if (event.key === "Escape") {
      setFocused(false);
      setNativeSuggestions([]);
      setRolltopSuggestions([]);
      return;
    }
    if (event.key === "Backspace" && !inputValue && recipients.length > 0) {
      event.preventDefault();
      removeRecipient(recipients.length - 1);
      return;
    }
    if (event.key === "Enter" && suggestions[activeSuggestion]) {
      event.preventDefault();
      choose(suggestions[activeSuggestion]);
      return;
    }
    if (event.key === "Enter" || event.key === "," || event.key === ";") {
      if (!inputValue.trim()) return;
      event.preventDefault();
      commitRecipients(inputValue);
      return;
    }
    if (event.key === "Tab" && inputValue.trim()) commitRecipients(inputValue);
  }

  async function enableAndroidContactSuggestions() {
    if (requestingNativeAccess) return;
    setRequestingNativeAccess(true);
    try {
      const access = await requestAndroidContactAccess();
      setNativeAccess(access);
      if (access !== "granted") {
        setNativeSuggestions([]);
        return;
      }
      const data = await androidContactSuggestions(query);
      setNativeAccess(data.access);
      setNativeSuggestions(data.contacts);
    } catch {
      setNativeAccess("permission_required");
      setNativeSuggestions([]);
    } finally {
      setRequestingNativeAccess(false);
    }
  }

  async function chooseAndroidContact() {
    if (pickingAndroidContact) return;
    setPickingAndroidContact(true);
    try {
      const contact = await pickAndroidContactEmail();
      if (!contact) return;
      commitRecipients(formatNativeRecipient(contact.name, contact.email));
    } catch {
      // The system picker may be unavailable or dismissed while the WebView is changing pages.
    } finally {
      setPickingAndroidContact(false);
    }
  }

  return (
    <div className="recipient-input">
      <div className="recipient-input-control">
        <div className="recipient-chip-list">
          {recipients.map((recipient, index) => (
            <span className={`recipient-chip ${recipient.valid ? "" : "invalid"}`} key={`${recipient.emailKey || recipient.raw.toLowerCase()}:${index}`} title={recipient.valid ? recipient.email : "Invalid email address"}>
              <span><EmailAddressText value={recipient.name || recipient.email || recipient.raw} /></span>
              <EmailAddressWarning value={recipient.raw} compact />
              <button type="button" title={`Remove ${recipient.name || recipient.email || "recipient"}`} aria-label={`Remove ${recipient.name || recipient.email || "recipient"}`} onClick={() => removeRecipient(index)}>
                <Icon name="close" />
              </button>
            </span>
          ))}
          <input
            ref={inputRef}
            value={inputValue}
            required={required && recipients.length === 0}
            aria-label="Add recipient"
            onFocus={() => setFocused(true)}
            onBlur={() => {
              if (inputValue.trim()) commitRecipients(inputValue);
              window.setTimeout(() => setFocused(false), 120);
            }}
            onChange={(event) => {
              const next = event.target.value;
              if (/[;,]$/.test(next)) commitRecipients(next);
              else setInputValue(next);
            }}
            onKeyDown={handleRecipientKeyDown}
          />
        </div>
        {nativeAvailable ? (
          <button
            className="ghost native-contact-picker"
            type="button"
            title="Choose Android contact"
            disabled={pickingAndroidContact}
            onClick={() => void chooseAndroidContact()}
          >
            <Icon name="group" />
          </button>
        ) : null}
      </div>
      {focused && (suggestions.length > 0 || (nativeAvailable && nativeAccess === "permission_required")) ? (
        <div className="recipient-suggest">
          {suggestions.map((contact, index) => (
            <button
              type="button"
              key={contact.key}
              title={contact.source === "android" ? "Android contact" : undefined}
              className={activeSuggestion === index ? "active" : undefined}
              onMouseDown={(event) => {
                event.preventDefault();
                choose(contact);
              }}
            >
              {contact.iconURL ? <img src={contact.iconURL} alt="" /> : <span>{(contact.name || contact.email).slice(0, 1).toUpperCase()}</span>}
              <strong><EmailAddressText value={contact.name || contact.email} /></strong>
              <small><EmailAddressText value={contact.email} /></small>
            </button>
          ))}
          {nativeAvailable && nativeAccess === "permission_required" ? (
            <button
              type="button"
              className="native-contact-enable"
              disabled={requestingNativeAccess}
              onMouseDown={(event) => {
                event.preventDefault();
                void enableAndroidContactSuggestions();
              }}
            >
              <span><Icon name="group" /></span>
              <strong>{requestingNativeAccess ? "Requesting access..." : "Enable Android contacts"}</strong>
              <small>Device suggestions</small>
            </button>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

function parseRecipientList(value: string): RecipientToken[] {
  return splitAddressList(value).map(parseRecipient).filter((recipient) => recipient.raw !== "");
}

function parseRecipient(rawValue: string): RecipientToken {
  const raw = rawValue.trim();
  const angle = raw.match(/^(.*)<([^<>]+)>\s*$/);
  const email = (angle ? angle[2] : raw).trim();
  const name = angle ? angle[1].trim().replace(/^"|"$/g, "") : "";
  const valid = /^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$/i.test(email);
  return { raw, name, email, emailKey: valid ? email.toLowerCase() : "", valid };
}

function dedupeRecipients(recipients: RecipientToken[]): RecipientToken[] {
  const seen = new Set<string>();
  return recipients.filter((recipient) => {
    const key = recipient.emailKey || `invalid:${recipient.raw.toLowerCase()}`;
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

function serializeRecipients(recipients: RecipientToken[]): string {
  return recipients.map((recipient) => recipient.raw).join(", ");
}

function mergeRecipientSuggestions(
  rolltop: ContactAutocomplete[],
  android: NativeContactEmail[]
): RecipientSuggestion[] {
  const serverRows = rolltop.map((contact) => ({
    key: `rolltop:${contact.contact_id}:${contact.email.toLowerCase()}`,
    name: contact.name,
    email: contact.email,
    iconURL: contact.icon_url,
    source: "rolltop" as const
  }));
  const nativeRows = android.map((contact) => ({
    key: `android:${contact.email.toLowerCase()}`,
    name: contact.name,
    email: contact.email,
    iconURL: "",
    source: "android" as const
  }));
  const seen = new Set<string>();
  const merged: RecipientSuggestion[] = [];
  for (let index = 0; index < Math.max(serverRows.length, nativeRows.length); index++) {
    for (const row of [serverRows[index], nativeRows[index]]) {
      if (!row) continue;
      const key = row.email.trim().toLowerCase();
      if (!key || seen.has(key)) continue;
      seen.add(key);
      merged.push(row);
      if (merged.length === 8) return merged;
    }
  }
  return merged;
}

function formatNativeRecipient(name: string, email: string): string {
  return formatAddress({ name, email });
}

function delay(ms: number): Promise<void> {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

function waitForFrame(): Promise<void> {
  return new Promise((resolve) => window.requestAnimationFrame(() => resolve()));
}
