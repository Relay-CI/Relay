import type { ComponentChildren } from "preact";
import { useEffect, useState } from "preact/hooks";
import { errorText, login, setup, type SessionInfo } from "../lib/api.ts";
import { loadSession } from "../lib/store.ts";
import { cliPort } from "../app.tsx";
import { Brand } from "../ui/brand.tsx";
import { Button, Field, Input, Note } from "../ui/kit.tsx";

export function Gate({ session }: { session: SessionInfo }) {
  const [choice, setChoice] = useState<"login" | "setup" | null>(null);
  const setupOpen = Boolean(session.setup_available);
  const view = choice ?? (setupOpen ? "setup" : "login");
  useEffect(() => {
    document.title = `${view === "setup" ? "Set up" : "Sign in"} · Relay`;
  }, [view]);
  return (
    <Frame>
      {view === "setup" ? (
        <Setup onLogin={session.legacy_mode ? () => setChoice("login") : undefined} />
      ) : (
        <Login token={Boolean(session.legacy_mode)} onSetup={setupOpen ? () => setChoice("setup") : undefined} />
      )}
    </Frame>
  );
}

export function GateMessage({ title, children, action }: { title: string; children: ComponentChildren; action?: ComponentChildren }) {
  return (
    <Frame>
      <div class="gate-message" role="status">
        <h1>{title}</h1>
        <p>{children}</p>
        {action && <div class="actions">{action}</div>}
      </div>
    </Frame>
  );
}

function Login({ token, onSetup }: { token: boolean; onSetup?: () => void }) {
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const port = token ? null : cliPort();
  async function submit(event: Event) {
    event.preventDefault();
    setBusy(true);
    setError("");
    try {
      const answer = await login(token ? password : { username, password, cliPort: port ?? undefined });
      if (port === null) await loadSession();
      else if (answer.cli_redirect) window.location.assign(answer.cli_redirect);
      else setError("The CLI did not accept the sign-in. Run the login command again.");
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }
  return (
    <form onSubmit={submit}>
      <h1>Sign in</h1>
      <p>
        {token ? (
          <>
            Paste the relay token of this server. It is stored in <code>data/token.txt</code>.
          </>
        ) : port !== null ? (
          "Sign in to connect the Relay CLI. Your terminal continues by itself."
        ) : (
          `Your account on ${window.location.hostname}.`
        )}
      </p>
      {!token && (
        <Field label="Username">
          <Input name="username" autocomplete="username" value={username} onInput={setUsername} required autofocus />
        </Field>
      )}
      <Field label={token ? "Relay token" : "Password"}>
        <Input name="password" type="password" autocomplete="current-password" value={password} onInput={setPassword} required autofocus={token} />
      </Field>
      {error && <Note tone="danger">{error}</Note>}
      <Button type="submit" tone="primary" busy={busy} disabled={!password || (!token && !username)}>
        {port !== null ? "Sign in and return to the CLI" : "Sign in"}
      </Button>
      {onSetup && (
        <Button tone="quiet" onClick={onSetup}>
          Create the first owner account
        </Button>
      )}
    </form>
  );
}

function Setup({ onLogin }: { onLogin?: () => void }) {
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [repeat, setRepeat] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const mismatch = repeat !== "" && repeat !== password;
  async function submit(event: Event) {
    event.preventDefault();
    setBusy(true);
    setError("");
    try {
      await setup({ username, password });
      await loadSession();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }
  return (
    <form onSubmit={submit}>
      <h1>Create the owner account</h1>
      <p>This server has no accounts yet. The owner manages projects, people and server settings.</p>
      <Field label="Username">
        <Input name="username" autocomplete="username" value={username} onInput={setUsername} required autofocus />
      </Field>
      <Field label="Password" hint="At least 8 characters.">
        <Input name="password" type="password" autocomplete="new-password" minLength={8} value={password} onInput={setPassword} required />
      </Field>
      <Field label="Repeat the password" error={mismatch ? "The passwords are different." : undefined}>
        <Input name="repeat" type="password" autocomplete="new-password" value={repeat} onInput={setRepeat} required />
      </Field>
      {error && <Note tone="danger">{error}</Note>}
      <Button type="submit" tone="primary" busy={busy} disabled={!username || password.length < 8 || repeat !== password}>
        Create account
      </Button>
      {onLogin && (
        <Button tone="quiet" onClick={onLogin}>
          Use the relay token instead
        </Button>
      )}
    </form>
  );
}

function Frame({ children }: { children: ComponentChildren }) {
  return (
    <main class="gate">
      <div class="gate-form">
        <Brand />
        {children}
        <span class="quiet">{window.location.host}</span>
      </div>
      <div class="gate-art" aria-hidden>
        <Lanes />
      </div>
    </main>
  );
}

/** relayd.run's nested squares, with one lane running through to the middle. */
function Lanes() {
  const rings = [330, 268, 206, 144, 82];
  return (
    <svg viewBox="0 0 800 900" preserveAspectRatio="xMidYMid slice" fill="none">
      <g transform="translate(420 450) rotate(45)">
        {rings.map((r, i) => (
          <rect key={r} x={-r} y={-r} width={r * 2} height={r * 2} rx={26 + r / 7} fill={i % 2 ? "var(--relay-bg)" : "var(--relay-panel-strong)"} stroke="var(--relay-line-strong)" stroke-width="1.5" />
        ))}
        <rect x="-30" y="-30" width="60" height="60" rx="14" fill="var(--relay-accent)" />
      </g>
      <path d="M-20 450H342" stroke="var(--relay-accent)" stroke-width="5" />
      {[70, 170, 236].map((x) => (
        <rect key={x} x={x - 9} y="441" width="18" height="18" rx="5" transform={`rotate(45 ${x} 450)`} fill="var(--relay-panel)" stroke="var(--relay-accent)" stroke-width="4" />
      ))}
    </svg>
  );
}
