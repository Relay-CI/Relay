import type { ComponentChildren, JSX, RefObject, TargetedKeyboardEvent } from "preact";
import { createContext, createPortal } from "preact";
import { useContext, useEffect, useId, useRef, useState } from "preact/hooks";
import { Check, ChevronDown, Copy, Ellipsis, X } from "lucide-preact";
import { errorText } from "../lib/api.ts";
import { Link } from "../lib/router.tsx";

type Children = { children?: ComponentChildren };

// ── Buttons ───────────────────────────────────────────────────────────────

type ButtonProps = Omit<JSX.IntrinsicElements["button"], "size" | "icon"> & {
  tone?: "primary" | "plain" | "quiet" | "danger";
  busy?: boolean;
  small?: boolean;
  icon?: ComponentChildren;
};

export function Button({ tone = "plain", busy, small, icon, children, disabled, type = "button", class: cls, ...rest }: ButtonProps) {
  return (
    <button {...rest} type={type} disabled={disabled || busy} aria-busy={busy || undefined} class={`btn btn-${tone}${small ? " btn-small" : ""} ${cls ?? ""}`}>
      {icon}
      {children && <span>{children}</span>}
    </button>
  );
}

export function LinkButton({ to, tone = "plain", small, icon, children }: Children & { to: string; tone?: ButtonProps["tone"]; small?: boolean; icon?: ComponentChildren }) {
  return (
    <Link to={to} class={`btn btn-${tone}${small ? " btn-small" : ""}`}>
      {icon}
      <span>{children}</span>
    </Link>
  );
}

export function IconButton({ label, children, ...rest }: JSX.IntrinsicElements["button"] & { label: string }) {
  return (
    <button type="button" title={label} aria-label={label} {...rest} class={`icon-btn ${rest.class ?? ""}`}>
      {children}
    </button>
  );
}

export function CopyButton({ value, label = "Copy" }: { value: string; label?: string }) {
  const [done, setDone] = useState(false);
  return (
    <IconButton
      label={done ? "Copied" : label}
      onClick={async () => {
        if (!(await copyText(value))) return toast("The browser blocked copying. Select the text and copy it.", "danger");
        setDone(true);
        setTimeout(() => setDone(false), 1500);
      }}
    >
      {done ? <Check size={14} /> : <Copy size={14} />}
    </IconButton>
  );
}

async function copyText(value: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(value);
    return true;
  } catch {
    // navigator.clipboard is missing on plain HTTP, where many servers start.
    const area = document.createElement("textarea");
    area.value = value;
    area.style.cssText = "position:fixed;opacity:0";
    (document.querySelector("dialog[open]") ?? document.body).appendChild(area);
    area.select();
    const ok = document.execCommand("copy");
    area.remove();
    return ok;
  }
}

/** A value to read or copy, such as an ID, an address or a command. */
export function Code({ children, copy = true, block }: { children: string; copy?: boolean; block?: boolean }) {
  return (
    <span class={block ? "code code-block" : "code"}>
      <code>{children}</code>
      {copy && <CopyButton value={children} />}
    </span>
  );
}

// ── Form controls ─────────────────────────────────────────────────────────

interface FieldProps extends Children {
  label: string;
  hint?: ComponentChildren;
  error?: string;
  wide?: boolean;
}

const FieldContext = createContext<{ id?: string; "aria-describedby"?: string; "aria-invalid"?: boolean }>({});

/** Ties the label and the hint to the control inside, so a screen reader names the field by its label alone. */
export function Field({ label, hint, error, wide, children }: FieldProps) {
  const id = useId();
  const note = error || hint;
  return (
    <div class={wide ? "field field-wide" : "field"}>
      <label class="field-label" for={id}>
        {label}
      </label>
      <FieldContext.Provider value={{ id, "aria-describedby": note ? `${id}-note` : undefined, "aria-invalid": error ? true : undefined }}>{children}</FieldContext.Provider>
      {note && (
        <span id={`${id}-note`} class={error ? "field-error" : "field-hint"}>
          {note}
        </span>
      )}
    </div>
  );
}

export const useField = () => useContext(FieldContext);

type InputProps = Omit<JSX.IntrinsicElements["input"], "value" | "onInput" | "role" | "type"> & { type?: string }  & { value: string | number; onInput: (value: string) => void };

export function Input({ value, onInput, class: cls, ...rest }: InputProps) {
  return <input {...useField()} autocomplete="off" spellcheck={false} {...(rest as JSX.IntrinsicElements["input"])} class={`input ${cls ?? ""}`} value={value} onInput={(e) => onInput(e.currentTarget.value)} />;
}

export function NumberInput({ value, onInput, ...rest }: Omit<InputProps, "value" | "onInput"> & { value: number | undefined; onInput: (value: number) => void }) {
  return <Input {...rest} type="number" inputmode="numeric" value={value || ""} onInput={(v) => onInput(Number(v) || 0)} />;
}

type AreaProps = Omit<JSX.IntrinsicElements["textarea"], "value" | "onInput"> & { value: string; onInput: (value: string) => void };

export function TextArea({ value, onInput, ...rest }: AreaProps) {
  return <textarea {...useField()} spellcheck={false} rows={4} {...rest} class="input input-area" value={value} onInput={(e) => onInput(e.currentTarget.value)} />;
}

export interface Option {
  value: string;
  label: string;
  hint?: string;
  disabled?: boolean;
}

type SelectProps = Omit<JSX.IntrinsicElements["select"], "value" | "onChange" | "role" | "multiple" | "size"> & { value: string; options: Option[]; onChange: (value: string) => void };

export function Select({ value, options, onChange, class: cls, ...rest }: SelectProps) {
  return (
    <span class={`select ${cls ?? ""}`}>
      <select {...useField()} {...rest} value={value} onChange={(e) => onChange(e.currentTarget.value)}>
        {options.map((o) => (
          <option key={o.value} value={o.value} disabled={o.disabled}>
            {o.label}
          </option>
        ))}
      </select>
      <ChevronDown size={14} aria-hidden />
    </span>
  );
}

/** One choice from a few, all visible. Arrow keys move, like radio buttons. */
export function Segmented({ label, value, options, onChange, disabled, showLabel }: { label: string; value: string; options: readonly Option[]; onChange: (value: string) => void; disabled?: boolean; showLabel?: boolean }) {
  const name = useId();
  const hint = options.find((o) => o.value === value)?.hint;
  return (
    <fieldset class="segmented" disabled={disabled}>
      <legend class={showLabel ? "field-label" : "sr-only"}>{label}</legend>
      <div class="segments">
        {options.map((o) => (
          <label key={o.value} class="segment">
            <input type="radio" name={name} value={o.value} checked={o.value === value} disabled={o.disabled} onChange={() => onChange(o.value)} />
            <span>{o.label}</span>
          </label>
        ))}
      </div>
      {hint && <p class="field-hint">{hint}</p>}
    </fieldset>
  );
}

export function Checkbox({ checked, onChange, disabled, children }: Children & { checked: boolean; onChange: (value: boolean) => void; disabled?: boolean }) {
  return (
    <label class="check">
      <input type="checkbox" checked={checked} disabled={disabled} onChange={(e) => onChange(e.currentTarget.checked)} />
      <span>{children}</span>
    </label>
  );
}

// ── Status ────────────────────────────────────────────────────────────────

export type Tone = "ok" | "busy" | "warn" | "danger" | "idle";

export function Status({ tone, children }: Children & { tone: Tone }) {
  return (
    <span class={`status tone-${tone}`}>
      <i aria-hidden />
      <span>{children}</span>
    </span>
  );
}

export function deployTone(status: string | undefined): Tone {
  if (status === "success" || status === "complete" || status === "succeeded") return "ok";
  if (status === "queued" || status === "running" || status === "building" || status === "live") return "busy";
  if (status === "failed" || status === "error") return "danger";
  return "idle";
}

// ── Layout ────────────────────────────────────────────────────────────────

export function Page({ title, intro, actions, children, wide }: Children & { title: string; intro?: ComponentChildren; actions?: ComponentChildren; wide?: boolean }) {
  useEffect(() => {
    document.title = `${title} · Relay`;
  }, [title]);
  return (
    <div class={wide ? "page page-wide" : "page"}>
      <header class="page-head">
        <div>
          <h1>{title}</h1>
          {intro && <p>{intro}</p>}
        </div>
        {actions && <div class="actions">{actions}</div>}
      </header>
      {children}
    </div>
  );
}

export function Section({ title, intro, actions, children, tone }: Children & { title?: string; intro?: ComponentChildren; actions?: ComponentChildren; tone?: "danger" }) {
  return (
    <section class={tone ? `section section-${tone}` : "section"}>
      {(title || actions) && (
        <header class="section-head">
          <div>
            {title && <h2>{title}</h2>}
            {intro && <p>{intro}</p>}
          </div>
          {actions && <div class="actions">{actions}</div>}
        </header>
      )}
      {children}
    </section>
  );
}

export function Empty({ title, children, action }: Children & { title: string; action?: ComponentChildren }) {
  return (
    <div class="empty">
      <Lattice />
      <h3>{title}</h3>
      {children && <p>{children}</p>}
      {action && <div class="actions">{action}</div>}
    </div>
  );
}

/** relayd.run's nested squares, here only where a page has nothing to show. */
function Lattice() {
  return (
    <svg class="lattice" viewBox="0 0 120 120" aria-hidden fill="none" stroke="currentColor">
      {[50, 38, 26, 14].map((r) => (
        <rect key={r} x={60 - r} y={60 - r} width={r * 2} height={r * 2} rx={r / 3} transform="rotate(45 60 60)" />
      ))}
    </svg>
  );
}

export function Note({ tone = "idle", title, children, action }: Children & { tone?: Tone; title?: string; action?: ComponentChildren }) {
  return (
    <div class={`note tone-${tone}`} role={tone === "danger" ? "alert" : undefined}>
      <div>
        {title && <strong>{title}</strong>}
        {children && <div>{children}</div>}
      </div>
      {action}
    </div>
  );
}

export function LoadError({ what, error, retry }: { what: string; error: string; retry: () => unknown }) {
  return (
    <Note tone="danger" title={`Could not load ${what}`} action={<Button small onClick={() => void Promise.resolve(retry()).catch(() => {})}>Try again</Button>}>
      {error}
    </Note>
  );
}

export function Skeleton({ rows = 4 }: { rows?: number }) {
  return (
    <div class="skeleton" aria-busy="true" aria-label="Loading">
      {Array.from({ length: rows }, (_, i) => (
        <i key={i} style={{ width: `${92 - ((i * 17) % 40)}%` }} />
      ))}
    </div>
  );
}

export function Facts({ items }: { items: [string, ComponentChildren][] }) {
  return (
    <dl class="facts">
      {items.map(([label, value]) => (
        <div key={label}>
          <dt>{label}</dt>
          <dd>{value ?? "–"}</dd>
        </div>
      ))}
    </dl>
  );
}

/** Labelled figures on one line, without boxes. */
export function Figures({ items }: { items: { label: string; value: ComponentChildren; note?: ComponentChildren; tone?: Tone }[] }) {
  return (
    <dl class="figures">
      {items.map((item) => (
        <div key={item.label}>
          <dt>{item.label}</dt>
          <dd class={item.tone ? `tone-${item.tone}` : undefined}>{item.value}</dd>
          {item.note && <dd class="figure-note">{item.note}</dd>}
        </div>
      ))}
    </dl>
  );
}

// ── Dialogs ───────────────────────────────────────────────────────────────

export function Dialog({ title, onClose, children, footer, wide, onSubmit }: Children & { title: string; onClose: () => void; footer?: ComponentChildren; wide?: boolean; onSubmit?: () => void }) {
  const ref = useRef<HTMLDialogElement>(null);
  const heading = useId();
  useEffect(() => {
    const dialog = ref.current!;
    const opener = document.activeElement as HTMLElement | null;
    if (!dialog.open) dialog.showModal();
    return () => {
      dialog.close();
      if (opener?.isConnected) opener.focus();
    };
  }, []);
  const body = (
    <>
      <header>
        <h2 id={heading}>{title}</h2>
        <IconButton label="Close" onClick={onClose}>
          <X size={16} />
        </IconButton>
      </header>
      <div class="dialog-body">{children}</div>
      {footer && <footer>{footer}</footer>}
    </>
  );
  return createPortal(
    <dialog
      ref={ref}
      class={wide ? "dialog dialog-wide" : "dialog"}
      aria-labelledby={heading}
      onCancel={(e) => {
        e.preventDefault();
        onClose();
      }}
      onPointerDown={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      {onSubmit ? (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            onSubmit();
          }}
        >
          {body}
        </form>
      ) : (
        <div class="dialog-inner">{body}</div>
      )}
    </dialog>,
    document.body,
  );
}

interface Ask {
  title: string;
  body: ComponentChildren;
  action: string;
  tone?: "danger" | "primary";
  /** Text the person has to type before the action is possible. */
  typed?: string;
  cancel?: string;
}

let openAsk: (ask: Ask & { answer: (ok: boolean) => void }) => void = () => {};

export function confirm(ask: Ask): Promise<boolean> {
  return new Promise((answer) => openAsk({ ...ask, answer }));
}

function ConfirmHost() {
  const [ask, setAsk] = useState<(Ask & { answer: (ok: boolean) => void }) | null>(null);
  const [text, setText] = useState("");
  openAsk = (next) => {
    ask?.answer(false);
    setText("");
    setAsk(next);
  };
  if (!ask) return null;
  const close = (ok: boolean) => {
    ask.answer(ok);
    setAsk(null);
  };
  const blocked = ask.typed !== undefined && text.trim() !== ask.typed;
  return (
    <Dialog
      title={ask.title}
      onClose={() => close(false)}
      onSubmit={() => !blocked && close(true)}
      footer={
        <>
          <Button onClick={() => close(false)}>{ask.cancel ?? "Cancel"}</Button>
          <Button type="submit" tone={ask.tone ?? "danger"} disabled={blocked}>
            {ask.action}
          </Button>
        </>
      }
    >
      <div class="prose">{ask.body}</div>
      {ask.typed !== undefined && (
        <Field label={`Type ${ask.typed} to confirm`}>
          <Input value={text} onInput={setText} autofocus />
        </Field>
      )}
    </Dialog>
  );
}

// ── Menu ──────────────────────────────────────────────────────────────────

export function usePopover(align: "start" | "end" = "end") {
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  useEffect(() => {
    const el = panel.current;
    if (!el) return;
    const onToggle = (event: Event) => setOpen((event as ToggleEvent).newState === "open");
    el.addEventListener("toggle", onToggle);
    return () => el.removeEventListener("toggle", onToggle);
  }, []);
  const show = () => {
    const el = panel.current!;
    const box = trigger.current!.getBoundingClientRect();
    el.showPopover();
    const { offsetWidth: w, offsetHeight: h } = el;
    const left = align === "end" ? box.right - w : box.left;
    const below = box.bottom + 6;
    el.style.left = `${Math.max(8, Math.min(left, innerWidth - w - 8))}px`;
    el.style.top = `${below + h > innerHeight - 8 && box.top - h - 6 > 8 ? box.top - h - 6 : below}px`;
  };
  return {
    open,
    trigger,
    panel,
    close: () => panel.current?.hidePopover(),
    toggle: () => (open ? panel.current?.hidePopover() : show()),
  };
}

export interface MenuItem {
  label: string;
  icon?: ComponentChildren;
  onSelect: () => void;
  danger?: boolean;
  disabled?: boolean;
  hint?: string;
}

export function Menu({ label, items, children, align = "end", class: cls }: { label: string; items: (MenuItem | null | false)[]; children?: ComponentChildren; align?: "start" | "end"; class?: string }) {
  const { open, trigger, panel, close, toggle } = usePopover(align);
  const shown = items.filter(Boolean) as MenuItem[];
  useEffect(() => {
    if (open) panel.current?.querySelector<HTMLElement>("button:not(:disabled)")?.focus();
  }, [open]);
  return (
    <>
      <button ref={trigger} type="button" class={cls ?? "icon-btn"} aria-label={label} title={children ? undefined : label} aria-haspopup="menu" aria-expanded={open} onClick={toggle}>
        {children ?? <Ellipsis size={16} />}
      </button>
      <div ref={panel} popover="auto" class="menu" role="menu" onKeyDown={moveFocus}>
        {shown.map((item) => (
          <button
            key={item.label}
            type="button"
            role="menuitem"
            disabled={item.disabled}
            class={item.danger ? "menu-danger" : undefined}
            onClick={() => {
              close();
              item.onSelect();
            }}
          >
            {item.icon}
            <span>
              {item.label}
              {item.hint && <small>{item.hint}</small>}
            </span>
          </button>
        ))}
      </div>
    </>
  );
}

export function moveFocus(event: TargetedKeyboardEvent<HTMLElement>) {
  const step = { ArrowDown: 1, ArrowRight: 1, ArrowUp: -1, ArrowLeft: -1 }[event.key];
  if (!step && event.key !== "Home" && event.key !== "End") return;
  event.preventDefault();
  const list = [...event.currentTarget.querySelectorAll<HTMLElement>("button:not(:disabled), a")];
  const at = list.indexOf(document.activeElement as HTMLElement);
  const next = event.key === "Home" ? 0 : event.key === "End" ? list.length - 1 : (at + step! + list.length) % list.length;
  list[next]?.focus();
}

// ── Toasts and actions ────────────────────────────────────────────────────

interface Toast {
  id: number;
  text: string;
  tone: "ok" | "danger";
}
let pushToast: (toast: Toast) => void = () => {};
let toastId = 0;

export function toast(text: string, tone: Toast["tone"] = "ok") {
  pushToast({ id: ++toastId, text, tone });
}

function ToastHost() {
  const [list, setList] = useState<Toast[]>([]);
  const box = useRef<HTMLDivElement>(null);
  const drop = (id: number) => setList((old) => old.filter((t) => t.id !== id));
  pushToast = (next) => {
    setList((old) => [...old.slice(-2), next]);
    setTimeout(() => drop(next.id), next.tone === "danger" ? 9000 : 4500);
  };
  useEffect(() => {
    // The top layer, so a message is visible above an open dialog.
    const el = box.current!;
    if (el.matches(":popover-open")) el.hidePopover();
    if (list.length) el.showPopover();
  }, [list]);
  return (
    <div ref={box} popover="manual" class="toasts" role="status" aria-live="polite">
      {list.map((t) => (
        <div key={t.id} class={`toast tone-${t.tone}`}>
          <i aria-hidden />
          <span>{t.text}</span>
          <IconButton label="Dismiss" onClick={() => drop(t.id)}>
            <X size={14} />
          </IconButton>
        </div>
      ))}
    </div>
  );
}

export function Overlays() {
  return (
    <>
      <ConfirmHost />
      <ToastHost />
    </>
  );
}

/** Runs one action at a time and reports how it went. */
export function useAction() {
  const [busy, setBusy] = useState("");
  async function run(name: string, action: () => Promise<unknown>, done?: string): Promise<boolean> {
    if (busy) return false;
    setBusy(name);
    try {
      await action();
      if (done) toast(done);
      return true;
    } catch (err) {
      toast(errorText(err), "danger");
      return false;
    } finally {
      setBusy("");
    }
  }
  return { busy, run };
}

export function useNow(ms: number): number {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = setInterval(() => document.visibilityState === "visible" && setNow(Date.now()), ms);
    return () => clearInterval(timer);
  }, [ms]);
  return now;
}

export function useWidth<T extends HTMLElement>(ref: RefObject<T | null>, initial = 800): number {
  const [width, setWidth] = useState(initial);
  useEffect(() => {
    const el = ref.current!;
    const measure = () => setWidth(el.clientWidth);
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);
  return width;
}
