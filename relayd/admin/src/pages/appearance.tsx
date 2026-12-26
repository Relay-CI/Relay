import { useLayoutEffect, useState } from "preact/hooks";
import { saveServerConfig } from "../lib/api.ts";
import { DEFAULT_LOOK, LOOK_OPTIONS, THEMES, serializeLook, type Look } from "../lib/look.ts";
import { useRole } from "../lib/store.ts";
import { previewLook, setColorMode, setSavedLook, useTheme, type ColorMode } from "../lib/theme.ts";
import { Button, Field, Note, Page, Section, Segmented, TextArea, moveFocus, useAction } from "../ui/kit.tsx";

const same = (a: Look, b: Look) => JSON.stringify(serializeLook(a)) === JSON.stringify(serializeLook(b));
const LABELS = { font: "Text font", radius: "Corners", density: "Spacing", sidebar: "Sidebar" } as const;

export default function Appearance() {
  const { mode, saved } = useTheme();
  const { isOwner } = useRole();
  const [draft, setDraft] = useState<Look | null>(null);
  const { busy, run } = useAction();
  const look = draft ?? saved;
  const changed = !same(look, saved);
  useLayoutEffect(() => previewLook(draft), [draft]);
  useLayoutEffect(() => () => previewLook(null), []);
  const set = (patch: Partial<Look>) => setDraft({ ...look, ...patch });
  const save = async () => {
    if (!(await run("save", () => saveServerConfig(serializeLook(look)), "Saved for everyone on this server"))) return;
    setSavedLook(look);
    setDraft(null);
  };
  return (
    <Page title="Appearance" intro="Changes show at once. Only light or dark is yours alone. The rest applies to everyone after an owner saves it.">
      <Section title="On this device">
        <Segmented
          label="Light or dark"
          value={mode}
          disabled={look.theme === "light"}
          onChange={(value) => setColorMode(value as ColorMode)}
          options={[
            { value: "dark", label: "Dark" },
            { value: "light", label: "Light" },
            { value: "system", label: "Like the system" },
          ]}
        />
        {look.theme === "light" && <p class="quiet">The Light theme is light on every device.</p>}
      </Section>
      <Section title="Theme">
        <div class="swatches" role="radiogroup" aria-label="Theme" onKeyDown={moveFocus}>
          {THEMES.map((t) => (
            <button key={t.id} type="button" role="radio" class="swatch" aria-checked={look.theme === t.id} tabIndex={look.theme === t.id ? 0 : -1} style={{ "--a": t.swatches[0], "--b": t.swatches[1], "--c": t.swatches[2] }} onClick={() => set({ theme: t.id })}>
              <i aria-hidden />
              <span>
                <span class="name">{t.name}</span>
                <span class="sub">{t.description}</span>
              </span>
            </button>
          ))}
        </div>
      </Section>
      <Section title="Details" intro="Headings and buttons keep Relay's own typeface.">
        {(Object.keys(LABELS) as (keyof typeof LABELS)[]).map((key) => (
          <Segmented key={key} showLabel label={LABELS[key]} value={look[key]} options={LOOK_OPTIONS[key]} onChange={(value) => set({ [key]: value })} />
        ))}
      </Section>
      <Section title="Custom CSS">
        <Field label="Rules" hint="Applied last, on every page. Start with the variables --relay-bg, --relay-panel, --relay-text and --relay-accent.">
          <TextArea rows={7} value={look.css} onInput={(css) => set({ css })} placeholder={":root { --relay-accent: #22c55e; }"} />
        </Field>
        {!same(look, DEFAULT_LOOK) && (
          <div class="actions">
            <Button onClick={() => setDraft({ ...DEFAULT_LOOK })}>Back to Relay's defaults</Button>
          </div>
        )}
      </Section>
      {changed && !isOwner && <Note action={<Button small onClick={() => setDraft(null)}>Undo</Button>}>This is a preview for you. Only an owner can save it for the server.</Note>}
      {changed && isOwner && (
        <div class="savebar" role="region" aria-label="Unsaved changes">
          <span>You see a preview. Nobody else does yet.</span>
          <div class="actions">
            <Button tone="quiet" onClick={() => setDraft(null)}>
              Undo
            </Button>
            <Button tone="primary" busy={busy !== ""} onClick={() => void save()}>
              Save for everyone
            </Button>
          </div>
        </div>
      )}
    </Page>
  );
}
