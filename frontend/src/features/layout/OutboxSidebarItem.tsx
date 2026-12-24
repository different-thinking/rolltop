// File overview: The outbox in the sidebar: mail waiting for a connection, and
// mail that needs the reader before it can go. It is there only while it holds
// something.

import { useState } from "react";
import { Icon } from "../../components/Icon";
import { removeQueuedMail, retryQueuedMail, useMailOutbox, type QueuedMailSummary } from "../../lib/mailOutbox";

export function OutboxSidebarItem({ userID, openCompose }: { userID: number; openCompose: (query?: string) => void }) {
  const mails = useMailOutbox(userID);
  const [toggled, setToggled] = useState<boolean | null>(null);
  if (mails.length === 0) return null;
  // Mail that will not go by itself, or did not go yet for a reason, opens the
  // list; the reader may still close it.
  const open = toggled ?? mails.some((mail) => mail.state !== "waiting" || mail.error !== "");

  async function discard(mail: QueuedMailSummary) {
    if (!window.confirm(`Discard "${mail.subject || "(no subject)"}"? It will not be sent, and its text is lost.`)) return;
    if (!(await removeQueuedMail(userID, mail.requestID))) window.alert("This message is being sent right now.");
  }

  async function retry(mail: QueuedMailSummary) {
    if (mail.state === "unconfirmed" && !window.confirm("This message may have arrived already. Send it again?")) return;
    if (!(await retryQueuedMail(userID, mail.requestID))) window.alert("This message is open for editing or being sent right now.");
  }

  return (
    <div className="outbox">
      <button type="button" className="folder outbox-toggle" aria-expanded={open} title="Mail that has not left this device yet" onClick={() => setToggled(!open)}>
        <span className="folder-name"><Icon name="send" />Outbox</span>
        <span className="folder-count">{mails.length}</span>
      </button>
      {open ? (
        <ul className="outbox-list" aria-label="Unsent messages">
          {mails.map((mail) => (
            <li key={mail.requestID} className={`outbox-entry ${mail.state}`}>
              <span className="outbox-entry-subject" title={mail.subject}>{mail.subject || "(no subject)"}</span>
              <span className="outbox-entry-to" title={mail.recipients}>To {mail.recipients || "nobody"}</span>
              <span className="outbox-entry-state">{stateText(mail)}</span>
              <span className="outbox-entry-actions">
                {mail.state !== "waiting" ? (
                  <button className="ghost" type="button" onClick={() => void retry(mail)}>{mail.state === "held" ? "Send" : "Send again"}</button>
                ) : null}
                {mail.editable ? (
                  <button className="ghost" type="button" onClick={() => openCompose(`outbox=${mail.requestID}`)}>Edit</button>
                ) : null}
                <button className="ghost" type="button" onClick={() => void discard(mail)}>Discard</button>
              </span>
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}

function stateText(mail: QueuedMailSummary): string {
  switch (mail.state) {
    case "waiting":
      return mail.error ? `Not sent yet, tried again every minute: ${mail.error}` : "Waiting for a connection";
    case "held":
      return "Opened for editing - not sent until you send it";
    case "unconfirmed":
      return mail.error || "It is not known whether this message arrived.";
    default:
      return `Not sent: ${mail.error || "the server refused it"}`;
  }
}
