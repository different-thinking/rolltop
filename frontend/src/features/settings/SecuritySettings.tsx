// File overview: Settings page for who can get into this account: the second
// factor, its recovery codes, and the other places it is signed in.

import { useCallback, useEffect, useState } from "react";
import type { FormEvent } from "react";
import { api } from "../../api";
import type { Toast } from "../../appTypes";
import type { SecurityState } from "../../types";
import { copyText } from "../../lib/clipboard";
import { messageFromError } from "../../lib/errors";
import { currentPushEndpoint } from "../../lib/pushEndpoint";
import { SettingsError, SettingsLoading } from "./SettingsUI";

type Task = "setup" | "disable" | "recovery" | null;

/** SecuritySettingsPanel manages two-factor sign-in and the account's sessions. */
export function SecuritySettingsPanel({ csrf, addToast }: {
  csrf: string;
  addToast: (message: string, kind?: Toast["kind"]) => number;
}) {
  const [state, setState] = useState<SecurityState | null>(null);
  // Apart from the state: the next answer no longer carries them, and they are
  // the reader's only copy until they say it is saved.
  const [newCodes, setNewCodes] = useState<string[]>();
  const [loadError, setLoadError] = useState("");
  const [task, setTask] = useState<Task>(null);
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    setLoadError("");
    try {
      setState(await api.security());
    } catch (err) {
      setLoadError(messageFromError(err));
    }
  }, []);

  useEffect(() => { void load(); }, [load]);

  function begin(next: Task) {
    setTask(next);
    setPassword("");
    setCode("");
    setError("");
  }

  async function run(request: () => Promise<SecurityState>, done: string, next: Task = null) {
    setBusy(true);
    setError("");
    try {
      const answer = await request();
      setState(answer);
      if (answer.recovery_codes || !answer.two_factor_enabled) setNewCodes(answer.recovery_codes);
      begin(next);
      if (done) addToast(done);
    } catch (err) {
      if (task) setError(messageFromError(err));
      else addToast(messageFromError(err), "error");
    } finally {
      setBusy(false);
    }
  }

  function submit(event: FormEvent) {
    event.preventDefault();
    if (task === "setup" && state?.secret) {
      void run(async () => api.enableTwoFactor(csrf, code, await currentPushEndpoint()), "Two-factor sign-in is on.");
    } else if (task === "setup") {
      void run(() => api.setupTwoFactor(csrf, password), "", "setup");
    } else if (task === "disable") {
      void run(() => api.disableTwoFactor(csrf, password, code), "Two-factor sign-in is off.");
    } else if (task === "recovery") {
      void run(() => api.replaceRecoveryCodes(csrf, password, code), "New recovery codes created. The old ones no longer work.");
    }
  }

  if (loadError) return <SettingsError message={loadError} onRetry={() => void load()} />;
  if (!state) return <SettingsLoading label="Loading security settings..." />;

  const confirming = task === "setup" && Boolean(state.secret);
  const asksPassword = task !== null && !confirming;
  const asksCode = confirming || task === "disable" || task === "recovery";

  return (
    <>
      <section className="panel security-settings">
        <h2>Two-factor sign-in</h2>
        <p className="muted">
          {state.two_factor_enabled
            ? `On. Signing in takes your password and a code from your authenticator app. ${state.recovery_codes_left} recovery ${state.recovery_codes_left === 1 ? "code is" : "codes are"} left.`
            : "Off. Turn it on so that your password alone is not enough to get into your mail."}
        </p>
        {newCodes ? <RecoveryCodes codes={newCodes} addToast={addToast} onDone={() => setNewCodes(undefined)} /> : null}
        {confirming ? <AuthenticatorSetup secret={state.secret || ""} url={state.otpauth_url || ""} /> : null}
        {task ? (
          <form className="security-form" onSubmit={submit}>
            {error ? <div className="error" role="alert">{error}</div> : null}
            {asksPassword ? (
              <div>
                <label htmlFor="security-password">Current password</label>
                <input id="security-password" type="password" autoComplete="current-password" autoFocus value={password} onChange={(event) => setPassword(event.target.value)} />
              </div>
            ) : null}
            {asksCode ? (
              <div>
                <label htmlFor="security-code">{confirming ? "Code from your app" : "Code from your app or a recovery code"}</label>
                <input id="security-code" autoComplete="one-time-code" inputMode={confirming ? "numeric" : undefined} autoFocus={confirming} value={code} required onChange={(event) => setCode(event.target.value)} />
              </div>
            ) : null}
            <div className="actions">
              <button className={task === "disable" ? "danger" : ""} disabled={busy}>
                {busy ? "Working..." : task === "disable" ? "Turn off" : task === "recovery" ? "Create new codes" : confirming ? "Turn on" : "Continue"}
              </button>
              <button className="secondary" type="button" disabled={busy} onClick={() => { begin(null); setState({ ...state, secret: undefined, otpauth_url: undefined }); }}>Cancel</button>
            </div>
          </form>
        ) : (
          <div className="actions">
            {state.two_factor_enabled ? (
              <>
                <button className="secondary" type="button" onClick={() => begin("recovery")}>New recovery codes</button>
                <button className="danger secondary" type="button" onClick={() => begin("disable")}>Turn off</button>
              </>
            ) : <button type="button" onClick={() => begin("setup")}>Turn on</button>}
          </div>
        )}
      </section>
      <section className="panel security-settings">
        <h2>Other sessions</h2>
        <p className="muted">
          {state.other_sessions === 0
            ? "You are signed in only here."
            : `You are signed in in ${state.other_sessions} other ${state.other_sessions === 1 ? "place" : "places"}.`}
          {" "}Signing out everywhere else also stops notifications on those devices and disconnects apps that read your mail through Mail MCP.
        </p>
        <div className="actions">
          <button className="secondary" type="button" disabled={busy} onClick={() => void run(async () => api.revokeOtherSessions(csrf, await currentPushEndpoint()), "Signed out everywhere else.")}>
            Sign out everywhere else
          </button>
        </div>
      </section>
    </>
  );
}

function AuthenticatorSetup({ secret, url }: { secret: string; url: string }) {
  const [path, setPath] = useState<{ d: string; size: number } | null>(null);

  // Drawn here, never by a web service: the picture is the secret.
  useEffect(() => {
    let current = true;
    void import("qrcode-generator").then(({ default: qrcode }) => {
      const qr = qrcode(0, "M");
      qr.addData(url);
      qr.make();
      const size = qr.getModuleCount();
      let d = "";
      for (let row = 0; row < size; row += 1) {
        for (let column = 0; column < size; column += 1) {
          if (qr.isDark(row, column)) d += `M${column + 4} ${row + 4}h1v1h-1z`;
        }
      }
      if (current) setPath({ d, size: size + 8 });
    }).catch(() => undefined);
    return () => { current = false; };
  }, [url]);

  return (
    <div className="security-setup">
      {path ? (
        <svg className="security-qr" viewBox={`0 0 ${path.size} ${path.size}`} role="img" aria-label="QR code for your authenticator app" shapeRendering="crispEdges">
          <rect width="100%" height="100%" fill="#fff" />
          <path d={path.d} fill="#000" />
        </svg>
      ) : null}
      <div>
        <p>Scan the QR code with an authenticator app, then enter the code it shows.</p>
        <p>On this phone, <a href={url}>open it in your authenticator app</a>, or enter this key by hand:</p>
        <code className="security-key">{secret.replace(/(.{4})(?=.)/g, "$1 ")}</code>
      </div>
    </div>
  );
}

function RecoveryCodes({ codes, addToast, onDone }: {
  codes: string[];
  addToast: (message: string, kind?: Toast["kind"]) => number;
  onDone: () => void;
}) {
  async function copy() {
    const copied = await copyText(codes.join("\n"));
    addToast(copied ? "Recovery codes copied." : "Could not copy. Write the codes down.", copied ? undefined : "error");
  }

  return (
    <div className="security-recovery notice">
      <strong>Save these recovery codes now</strong>
      <p>They are shown only once. Each one signs you in one time if you lose your phone. Keep them somewhere other than this mailbox.</p>
      <ul>{codes.map((entry) => <li key={entry}><code>{entry}</code></li>)}</ul>
      <div className="actions">
        <button type="button" className="secondary" onClick={() => void copy()}>Copy</button>
        <button type="button" onClick={onDone}>I have saved them</button>
      </div>
    </div>
  );
}
