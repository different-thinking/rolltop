// File overview: Settings page for relay rules -- an IMAP inbox Rolltop does
// not mirror, whose new mail is forwarded with a sender address of the
// reader's choosing.

import { useCallback, useEffect, useId, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Icon } from "../../../frontend/src/components/Icon";
import { SettingsEmpty, SettingsError, SettingsLoading, SettingsPage } from "../../../frontend/src/features/settings/SettingsUI";
import { displayDateTime } from "../../../frontend/src/lib/format";
import type { AccountSettingsRouteContext, AccountSettingsRuntimePlugin } from "../../../frontend/src/plugins/runtime";

const apiBase = "/api/plugins/forward_relay";
const settingsPath = "/settings/account/plugins/forward-relay";

type HistoryEntry = {
  id: number;
  source_uid: number;
  message_id: string;
  original_from: string;
  subject: string;
  size_bytes: number;
  status: "sent" | "failed" | "skipped" | "retrying" | string;
  attempts: number;
  error: string;
  created_at: number;
  updated_at: number;
};

type Rule = {
  id: number;
  name: string;
  enabled: boolean;
  imap: { host: string; port: number; security: string; username: string; mailbox: string; has_password: boolean };
  smtp: { host: string; port: number; security: string; same_login: boolean; username: string; has_password: boolean };
  from_name: string;
  from_address: string;
  forward_to: string;
  state: string;
  last_error: string;
  last_checked_at: number;
  last_forwarded_at: number;
  next_retry_at: number;
  forwarded_total: number;
  failed_total: number;
  notify_failures: boolean;
  recent: HistoryEntry[];
};

type Draft = {
  id: number;
  name: string;
  enabled: boolean;
  imap_host: string;
  imap_port: string;
  imap_username: string;
  imap_password: string;
  imap_mailbox: string;
  smtp_host: string;
  smtp_security: "tls" | "starttls";
  smtp_port: string;
  smtp_same_login: boolean;
  smtp_username: string;
  smtp_password: string;
  from_name: string;
  from_address: string;
  forward_to: string;
  notify_failures: boolean;
};

const emptyDraft: Draft = {
  id: 0,
  name: "",
  enabled: true,
  imap_host: "",
  imap_port: "993",
  imap_username: "",
  imap_password: "",
  imap_mailbox: "INBOX",
  smtp_host: "",
  smtp_security: "tls",
  smtp_port: "465",
  smtp_same_login: true,
  smtp_username: "",
  smtp_password: "",
  from_name: "",
  from_address: "",
  forward_to: "",
  notify_failures: true
};

function draftFromRule(rule: Rule): Draft {
  return {
    id: rule.id,
    name: rule.name,
    // A rule switched off for a refused login is saved to be switched back on:
    // entering the right password is the whole point of opening it.
    enabled: rule.enabled || rule.state === "needs_credentials",
    imap_host: rule.imap.host,
    imap_port: String(rule.imap.port || 993),
    imap_username: rule.imap.username,
    imap_password: "",
    imap_mailbox: rule.imap.mailbox || "INBOX",
    smtp_host: rule.smtp.host === rule.imap.host ? "" : rule.smtp.host,
    smtp_security: rule.smtp.security === "starttls" ? "starttls" : "tls",
    smtp_port: String(rule.smtp.port || 465),
    smtp_same_login: rule.smtp.same_login,
    smtp_username: rule.smtp.username,
    smtp_password: "",
    from_name: rule.from_name,
    from_address: rule.from_address,
    forward_to: rule.forward_to,
    notify_failures: rule.notify_failures
  };
}

function payload(draft: Draft) {
  return {
    name: draft.name,
    enabled: draft.enabled,
    imap: {
      host: draft.imap_host,
      port: Number(draft.imap_port) || 993,
      security: "tls",
      username: draft.imap_username,
      password: draft.imap_password,
      mailbox: draft.imap_mailbox
    },
    smtp: {
      host: draft.smtp_host,
      port: Number(draft.smtp_port) || 0,
      security: draft.smtp_security,
      same_login: draft.smtp_same_login,
      username: draft.smtp_same_login ? "" : draft.smtp_username,
      password: draft.smtp_same_login ? "" : draft.smtp_password
    },
    from_name: draft.from_name,
    from_address: draft.from_address,
    forward_to: draft.forward_to,
    notify_failures: draft.notify_failures
  };
}

async function requestJSON<T>(url: string, init: RequestInit = {}): Promise<T> {
  const response = await fetch(url, {
    credentials: "same-origin",
    ...init,
    headers: {
      Accept: "application/json",
      ...(init.body ? { "Content-Type": "application/json" } : {}),
      ...(init.headers || {})
    }
  });
  const text = await response.text();
  let data: Record<string, unknown> = {};
  if (text) {
    try {
      data = JSON.parse(text) as Record<string, unknown>;
    } catch {
      throw new Error(response.ok ? "The server returned an invalid response." : response.statusText || "Request failed");
    }
  }
  if (!response.ok) {
    throw new Error(typeof data.error === "string" ? data.error : response.statusText || "Request failed");
  }
  return data as T;
}

function when(seconds: number): string {
  if (!seconds) return "";
  return displayDateTime(new Date(seconds * 1000).toISOString());
}

const stateLabels: Record<string, string> = {
  queued: "Starting",
  watching: "Watching",
  retrying: "Retrying",
  paused: "Paused",
  needs_credentials: "Login refused"
};

const statusLabels: Record<string, string> = {
  sent: "Forwarded",
  failed: "Not sent",
  skipped: "Skipped",
  retrying: "Retrying"
};

function Field({ label, value, onChange, type = "text", placeholder = "", required = false, autoComplete }: {
  label: string;
  value: string;
  onChange: (value: string) => void;
  type?: string;
  placeholder?: string;
  required?: boolean;
  autoComplete?: string;
}) {
  return (
    <div>
      <label>
        {label}
        <input
          type={type}
          value={value}
          placeholder={placeholder}
          required={required}
          autoComplete={autoComplete}
          onChange={(event) => onChange(event.target.value)}
        />
      </label>
    </div>
  );
}

// Password managers do not ignore autoComplete="new-password" in every case,
// and these are not the reader's own Rolltop login: a manager that fills the
// first rule's password into the second rule's form produces a refusal that
// looks like a wrong password typed by hand. These attributes are the opt-outs
// the common managers read.
const passwordManagerIgnore = { "data-1p-ignore": "true", "data-lpignore": "true", "data-bwignore": "true", "data-form-type": "other" };

// PasswordField can show what it holds, because what the server refused is
// exactly what is in the field, and dots cannot show a pasted space or a
// password the browser filled in by itself.
function PasswordField({ label, value, onChange, placeholder = "", required = false }: {
  label: string;
  value: string;
  onChange: (value: string) => void;
  placeholder?: string;
  required?: boolean;
}) {
  const [visible, setVisible] = useState(false);
  const id = useId();
  const padded = value !== "" && value !== value.trim();
  // The button sits beside the label rather than inside it, so it is not read
  // out as part of the field's name.
  return (
    <div>
      {/* The host spaces a label holding its input; these keep the same spacing for one beside it. */}
      <label htmlFor={id} style={{ marginBottom: 0 }}>{label}</label>
      <span style={{ display: "flex", gap: "6px", alignItems: "center", marginBottom: "8px" }}>
        <input
          id={id}
          style={{ flex: 1, minWidth: 0 }}
          type={visible ? "text" : "password"}
          value={value}
          placeholder={placeholder}
          required={required}
          autoComplete="new-password"
          autoCapitalize="off"
          autoCorrect="off"
          spellCheck={false}
          {...passwordManagerIgnore}
          onChange={(event) => onChange(event.target.value)}
        />
        <button
          type="button"
          className="secondary"
          aria-controls={id}
          aria-label={visible ? "Hide password" : "Show password"}
          aria-pressed={visible}
          title={visible ? "Hide password" : "Show password"}
          onClick={() => setVisible((shown) => !shown)}
        >
          <Icon name={visible ? "eye_slash" : "eye"} />
        </button>
      </span>
      {padded ? <p className="muted">The password starts or ends with a space. It is sent exactly as written.</p> : null}
    </div>
  );
}

function RuleForm({ draft, existing, saving, onChange, onSubmit, onCancel }: {
  draft: Draft;
  existing: Rule | null;
  saving: boolean;
  onChange: (patch: Partial<Draft>) => void;
  onSubmit: (event: FormEvent) => void;
  onCancel: () => void;
}) {
  return (
    <form className="panel" onSubmit={onSubmit}>
      <h2>{existing ? `Edit ${existing.name}` : "New forwarding rule"}</h2>
      <div className="grid">
        <Field label="Name" value={draft.name} required placeholder="DATEV invoices" onChange={(name) => onChange({ name })} />
      </div>

      <h3>Watched mailbox</h3>
      <p className="muted">
        Rolltop reads this mailbox only to forward what arrives. It does not download it into Rolltop,
        and it never marks, moves or deletes anything there. Mail already in the mailbox is not forwarded.
      </p>
      <div className="grid">
        <Field label="IMAP server" value={draft.imap_host} required placeholder="w0123456.kasserver.com" onChange={(imap_host) => onChange({ imap_host })} />
        <Field label="Port (SSL/TLS)" value={draft.imap_port} type="number" onChange={(imap_port) => onChange({ imap_port })} />
        <Field label="Username" value={draft.imap_username} required autoComplete="off" onChange={(imap_username) => onChange({ imap_username })} />
        <PasswordField
          label="Password"
          value={draft.imap_password}
          required={!existing}
          placeholder={existing?.imap.has_password ? "Unchanged" : ""}
          onChange={(imap_password) => onChange({ imap_password })}
        />
        <Field label="Folder" value={draft.imap_mailbox} onChange={(imap_mailbox) => onChange({ imap_mailbox })} />
      </div>

      <h3>Forwarding</h3>
      <div className="grid">
        <Field label="Forward to" value={draft.forward_to} required placeholder="upload@example.com" onChange={(forward_to) => onChange({ forward_to })} />
        <Field label="Send as (From address)" value={draft.from_address} type="email" required placeholder="invoices@example.com" onChange={(from_address) => onChange({ from_address })} />
        <Field label="Sender name (optional)" value={draft.from_name} onChange={(from_name) => onChange({ from_name })} />
      </div>
      <p className="muted">
        The message goes out unchanged. Only its From header is replaced; the original sender stays
        readable as X-Original-From. Separate several recipients with commas.
      </p>

      <h3>Outgoing server</h3>
      <div className="grid">
        <Field label="SMTP server" value={draft.smtp_host} placeholder={draft.imap_host || "Same as the IMAP server"} onChange={(smtp_host) => onChange({ smtp_host })} />
        <div>
          <label>
            Encryption
            <select
              value={draft.smtp_security}
              onChange={(event) => {
                const smtp_security = event.target.value === "starttls" ? "starttls" : "tls";
                onChange({ smtp_security, smtp_port: smtp_security === "starttls" ? "587" : "465" });
              }}
            >
              <option value="tls">SSL/TLS</option>
              <option value="starttls">STARTTLS</option>
            </select>
          </label>
        </div>
        <Field label="Port" value={draft.smtp_port} type="number" onChange={(smtp_port) => onChange({ smtp_port })} />
      </div>
      <div className="checks">
        <label>
          <input type="checkbox" checked={draft.smtp_same_login} onChange={(event) => onChange({ smtp_same_login: event.target.checked })} />
          {" "}Send with the mailbox's own login
        </label>
      </div>
      {!draft.smtp_same_login ? (
        <div className="grid">
          <Field label="SMTP username" value={draft.smtp_username} required autoComplete="off" onChange={(smtp_username) => onChange({ smtp_username })} />
          <PasswordField
            label="SMTP password"
            value={draft.smtp_password}
            placeholder={existing?.smtp.has_password ? "Unchanged" : ""}
            onChange={(smtp_password) => onChange({ smtp_password })}
          />
        </div>
      ) : null}
      <p className="muted">
        Creating a rule logs in to both servers once to check the settings; saving an edit checks
        again whichever connection it changed. The outgoing server has to allow sending as the From
        address above.
      </p>

      <h3>When something goes wrong</h3>
      <div className="checks">
        <label>
          <input type="checkbox" checked={draft.notify_failures} onChange={(event) => onChange({ notify_failures: event.target.checked })} />
          {" "}Email me
        </label>
      </div>
      <p className="muted">
        A message to your own address, sent from your primary sending identity: when a login is
        refused, when forwarding has not worked for two hours (and again once it works), and when a
        message could not be forwarded. Each is sent once.
      </p>
      <div className="actions">
        <button type="submit" disabled={saving}>{saving ? "Checking…" : existing ? "Save" : "Create rule"}</button>
        <button className="secondary" type="button" onClick={onCancel} disabled={saving}>Cancel</button>
      </div>
    </form>
  );
}

function mergeHistory(recent: HistoryEntry[], full: HistoryEntry[]): HistoryEntry[] {
  const fresh = new Map(recent.map((entry) => [entry.id, entry]));
  const merged = full.map((entry) => fresh.get(entry.id) || entry);
  const known = new Set(full.map((entry) => entry.id));
  for (const entry of recent) {
    if (!known.has(entry.id)) merged.push(entry);
  }
  return merged.sort((a, b) => b.id - a.id);
}

function RuleCard({ rule, busy, onEdit, onToggle, onRun, onDelete }: {
  rule: Rule;
  busy: boolean;
  onEdit: () => void;
  onToggle: () => void;
  onRun: () => void;
  onDelete: () => void;
}) {
  const [showAll, setShowAll] = useState(false);
  const [history, setHistory] = useState<HistoryEntry[] | null>(null);
  const [historyError, setHistoryError] = useState("");
  // The full history is fetched once; the rows the list refresh brings back
  // are newer copies of some of them and replace them by ledger id.
  const entries = showAll && history ? mergeHistory(rule.recent, history) : rule.recent;

  async function loadAll() {
    try {
      const data = await requestJSON<{ history: HistoryEntry[] }>(`${apiBase}/rules/${rule.id}/history`);
      setHistory(data.history || []);
      setHistoryError("");
      setShowAll(true);
    } catch (err) {
      setHistoryError(err instanceof Error ? err.message : String(err));
    }
  }

  return (
    <section className="panel">
      <div className="panel-headline">
        <h2><Icon name="forward" /> {rule.name}</h2>
        <span className="muted">{stateLabels[rule.state] || rule.state}</span>
      </div>
      <p>
        New mail in <strong>{rule.imap.mailbox}</strong> of <strong>{rule.imap.username}</strong> ({rule.imap.host})
        {" "}is forwarded to <strong>{rule.forward_to}</strong> as{" "}
        <strong>{rule.from_name ? `${rule.from_name} <${rule.from_address}>` : rule.from_address}</strong>.
      </p>
      {rule.last_error ? <p className="error-text" role="alert">{rule.last_error}</p> : null}
      <p className="muted">
        {rule.forwarded_total} forwarded{rule.failed_total ? `, ${rule.failed_total} not sent` : ""}
        {rule.last_forwarded_at ? ` · last forward ${when(rule.last_forwarded_at)}` : ""}
        {rule.last_checked_at ? ` · checked ${when(rule.last_checked_at)}` : ""}
        {rule.state === "retrying" && rule.next_retry_at ? ` · next try ${when(rule.next_retry_at)}` : ""}
      </p>
      <div className="actions">
        <button className="secondary" type="button" onClick={onEdit} disabled={busy}><Icon name="edit" />Edit</button>
        <button className="secondary" type="button" onClick={onToggle} disabled={busy}>
          <Icon name={rule.enabled ? "pause" : "play"} />{rule.enabled ? "Pause" : "Resume"}
        </button>
        <button className="secondary" type="button" onClick={onRun} disabled={busy || !rule.enabled}><Icon name="sync" />Check now</button>
        <button className="ghost" type="button" onClick={onDelete} disabled={busy}><Icon name="delete" />Delete</button>
      </div>
      {entries.length > 0 ? (
        <table>
          <thead>
            <tr><th>When</th><th>Original sender</th><th>Subject</th><th>Result</th></tr>
          </thead>
          <tbody>
            {entries.map((entry) => (
              <tr key={entry.id}>
                <td>{when(entry.updated_at)}</td>
                <td>{entry.original_from}</td>
                <td>{entry.subject || "(no subject)"}</td>
                <td title={entry.error || undefined}>
                  {statusLabels[entry.status] || entry.status}
                  {entry.status === "retrying" && entry.attempts > 1 ? ` (${entry.attempts} attempts)` : ""}
                  {entry.error ? <div className="muted">{entry.error}</div> : null}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : (
        <p className="muted">Nothing forwarded yet.</p>
      )}
      {historyError ? <p className="error-text">{historyError}</p> : null}
      {!showAll && rule.recent.length >= 10 ? (
        <button className="ghost" type="button" onClick={() => void loadAll()}>Show more history</button>
      ) : null}
    </section>
  );
}

function ForwardRelaySettings({ csrf, navigate, addToast }: AccountSettingsRouteContext) {
  const [rules, setRules] = useState<Rule[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [loadError, setLoadError] = useState("");
  const [draft, setDraft] = useState<Draft | null>(null);
  const [saving, setSaving] = useState(false);
  const [busyIDs, setBusyIDs] = useState<ReadonlySet<number>>(() => new Set());
  // Only the newest list request may draw: the poll and the refresh after an
  // action overlap, and an older answer would bring back a deleted rule.
  const loadSeq = useRef(0);

  const load = useCallback(async () => {
    const seq = ++loadSeq.current;
    try {
      const data = await requestJSON<{ rules: Rule[] }>(`${apiBase}/rules`);
      if (seq !== loadSeq.current) return;
      setRules(data.rules || []);
      setLoadError("");
    } catch (err) {
      if (seq !== loadSeq.current) return;
      setLoadError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoaded(true);
    }
  }, []);

  useEffect(() => {
    void load();
    const timer = window.setInterval(() => void load(), 30_000);
    return () => window.clearInterval(timer);
  }, [load]);

  const editing = draft && draft.id ? rules.find((rule) => rule.id === draft.id) || null : null;

  async function save(event: FormEvent) {
    event.preventDefault();
    if (!draft) return;
    const submitted = draft;
    setSaving(true);
    try {
      await requestJSON(submitted.id ? `${apiBase}/rules/${submitted.id}` : `${apiBase}/rules`, {
        method: submitted.id ? "PUT" : "POST",
        headers: { "X-CSRF-Token": csrf },
        body: JSON.stringify(payload(submitted))
      });
      addToast(submitted.id ? "Forwarding rule saved." : "Forwarding rule created. New mail will be forwarded from now on.");
      // Close the form only if it still holds what was submitted.
      setDraft((current) => (current === submitted ? null : current));
      await load();
    } catch (err) {
      addToast(err instanceof Error ? err.message : String(err), "error");
    } finally {
      setSaving(false);
    }
  }

  async function act(rule: Rule, action: () => Promise<unknown>, done: string) {
    setBusyIDs((current) => new Set(current).add(rule.id));
    try {
      await action();
      if (done) addToast(done);
      await load();
    } catch (err) {
      addToast(err instanceof Error ? err.message : String(err), "error");
    } finally {
      setBusyIDs((current) => {
        const next = new Set(current);
        next.delete(rule.id);
        return next;
      });
    }
  }

  const toggle = (rule: Rule) => act(rule, () => requestJSON(`${apiBase}/rules/${rule.id}/enabled`, {
    method: "POST",
    headers: { "X-CSRF-Token": csrf },
    body: JSON.stringify({ enabled: !rule.enabled })
  }), rule.enabled ? "Rule paused." : "Rule resumed.");

  const run = (rule: Rule) => act(rule, () => requestJSON(`${apiBase}/rules/${rule.id}/run`, {
    method: "POST",
    headers: { "X-CSRF-Token": csrf },
    body: JSON.stringify({})
  }), "Checking for new mail.");

  const remove = (rule: Rule) => {
    if (!window.confirm(`Delete the rule "${rule.name}"? Mail in the watched mailbox stays where it is.`)) return;
    void act(rule, () => requestJSON(`${apiBase}/rules/${rule.id}`, {
      method: "DELETE",
      headers: { "X-CSRF-Token": csrf }
    }), "Rule deleted.");
  };

  return (
    <SettingsPage
      title="Forward with sender"
      description="Forward new mail from a mailbox Rolltop does not sync, with a sender address of your choice."
      backPath="/settings/account/plugins"
      navigate={navigate}
      actions={!draft ? (
        <button type="button" onClick={() => setDraft({ ...emptyDraft })}><Icon name="add" />New rule</button>
      ) : null}
    >
      {draft ? (
        <RuleForm
          // A form per rule: a password shown for one rule must not stay shown
          // when the reader goes on to edit another.
          key={draft.id ? `rule-${draft.id}` : "new"}
          draft={draft}
          existing={editing}
          saving={saving}
          onChange={(patch) => setDraft((current) => (current ? { ...current, ...patch } : current))}
          onSubmit={(event) => void save(event)}
          onCancel={() => setDraft(null)}
        />
      ) : null}
      {!loaded ? <SettingsLoading label="Loading forwarding rules..." /> : null}
      {loaded && loadError ? <SettingsError message={loadError} onRetry={() => void load()} /> : null}
      {loaded && !loadError && rules.length === 0 && !draft ? (
        <SettingsEmpty
          icon="forward"
          title="No forwarding rules"
          description="A rule watches one mailbox and forwards each new message unchanged, except that it is sent from an address you choose. Use it where a recipient accepts mail only from a registered sender."
          action={<button type="button" onClick={() => setDraft({ ...emptyDraft })}><Icon name="add" />New rule</button>}
        />
      ) : null}
      {rules.map((rule) => (
        <RuleCard
          key={rule.id}
          rule={rule}
          busy={busyIDs.has(rule.id)}
          onEdit={() => setDraft(draftFromRule(rule))}
          onToggle={() => void toggle(rule)}
          onRun={() => void run(rule)}
          onDelete={() => remove(rule)}
        />
      ))}
    </SettingsPage>
  );
}

export default {
  accountSettingsRoutes: [
    {
      path: settingsPath,
      title: "Forward with sender",
      label: "Forward with sender",
      description: "Forward new mail from an unsynced mailbox with a sender address of your choice.",
      icon: "forward",
      section: "plugins",
      render: (context: AccountSettingsRouteContext) => <ForwardRelaySettings {...context} />
    }
  ]
} satisfies AccountSettingsRuntimePlugin;
