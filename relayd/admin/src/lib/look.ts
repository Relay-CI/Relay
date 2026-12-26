// The saved look: a preset plus font, corners, density, sidebar and custom CSS.
// The options sit in one comment at the top of `theme_css`. Before that they
// were stored as CSS snippets, which parseLook still understands.
export interface Look {
  theme: string;
  font: string;
  radius: string;
  density: string;
  sidebar: string;
  css: string;
}

export const DEFAULT_LOOK: Look = { theme: "default", font: "inter", radius: "default", density: "default", sidebar: "default", css: "" };

export const THEMES = [
  { id: "default", name: "Graphite", description: "Black surfaces, orange signal", swatches: ["#0a0a0a", "#ff8833", "#fafafa"] },
  { id: "midnight-blue", name: "Midnight Blue", description: "Blue on deep navy", swatches: ["#05080f", "#5b93ff", "#e8edf8"] },
  { id: "forest", name: "Forest", description: "Green on dark slate", swatches: ["#050c08", "#3ccb74", "#e2f0e8"] },
  { id: "amber", name: "Amber", description: "Warm amber on charcoal", swatches: ["#0c0a06", "#f5a524", "#f5f0e8"] },
  { id: "synthwave", name: "Synthwave", description: "Violet and pink on near-black", swatches: ["#07040f", "#b77dff", "#f0e8ff"] },
  { id: "light", name: "Light", description: "Always light, on every device", swatches: ["#f4f4f4", "#1d4ed8", "#111111"] },
];

export const LOOK_OPTIONS = {
  font: [
    { value: "inter", label: "Inter" },
    { value: "system", label: "System" },
    { value: "geist", label: "Geist" },
    { value: "jetbrains", label: "JetBrains Mono" },
    { value: "ibm", label: "IBM Plex Mono" },
  ],
  radius: [
    { value: "sharp", label: "Sharp" },
    { value: "default", label: "Default" },
    { value: "rounded", label: "Rounded" },
    { value: "pill", label: "Pill" },
  ],
  density: [
    { value: "compact", label: "Compact" },
    { value: "default", label: "Default" },
    { value: "comfortable", label: "Comfortable" },
  ],
  sidebar: [
    { value: "default", label: "Default" },
    { value: "bordered", label: "Bordered" },
    { value: "flat", label: "Flat" },
    { value: "accent", label: "Accent tint" },
  ],
} as const;

type OptionKey = keyof typeof LOOK_OPTIONS;
const KEYS = Object.keys(LOOK_OPTIONS) as OptionKey[];

const google = (family: string, weights: string, name: string, generic: string) =>
  `@import url('https://fonts.googleapis.com/css2?family=${family}:wght@${weights}&display=swap'); :root { --relay-font: '${name}', ${generic}; } body { font-family: var(--relay-font); }`;

const OLD_SNIPPETS: [OptionKey, string, string][] = [
  ["font", "inter", google("Inter", "400;500;600;700", "Inter", "sans-serif")],
  ["font", "geist", google("Geist", "400;500;600;700", "Geist", "sans-serif")],
  ["font", "jetbrains", google("JetBrains+Mono", "400;500;600", "JetBrains Mono", "monospace")],
  ["font", "ibm", google("IBM+Plex+Mono", "400;500;600", "IBM Plex Mono", "monospace")],
  ["radius", "sharp", ":root { --radius: 0px; --relay-radius: 0px; } .rounded, .rounded-lg, .rounded-xl, .rounded-md, .rounded-sm { border-radius: 0 !important; }"],
  ["radius", "rounded", ":root { --radius: 12px; } .rounded { border-radius: 8px; } .rounded-lg { border-radius: 12px; } .rounded-xl { border-radius: 16px; } .rounded-md { border-radius: 8px; }"],
  ["radius", "pill", ":root { --radius: 9999px; } .rounded, .rounded-md, .rounded-lg, .rounded-xl { border-radius: 24px; }"],
  ["density", "compact", ":root { --relay-spacing: 0.75; } .p-5 { padding: 1rem; } .p-3 { padding: 0.5rem; } .gap-3 { gap: 0.5rem; } .gap-5 { gap: 0.75rem; }"],
  ["density", "comfortable", ":root { --relay-spacing: 1.25; } .p-5 { padding: 1.75rem; } .p-3 { padding: 1rem; } .gap-3 { gap: 1rem; } .gap-5 { gap: 1.5rem; }"],
  ["sidebar", "bordered", "aside { border-right: 1px solid var(--relay-line-strong) !important; background: var(--relay-panel) !important; }"],
  ["sidebar", "flat", "aside { background: var(--relay-bg) !important; border-right: none !important; }"],
  ["sidebar", "accent", "aside { background: color-mix(in srgb, var(--relay-accent) 6%, var(--relay-bg)) !important; }"],
  ["sidebar", "bordered", "aside { border-right: 1px solid rgba(255,255,255,0.12) !important; background: rgba(0,0,0,0.6) !important; backdrop-filter: blur(12px); }"],
  ["sidebar", "accent", "aside { background: color-mix(in srgb, var(--relay-accent) 6%, #000) !important; }"],
];

const MARKER = /\/\* relay-look ([^*]*)\*\/\n?/;

function known(key: OptionKey, value: string | undefined): string | undefined {
  return LOOK_OPTIONS[key].find((option) => option.value === value)?.value;
}

export function parseLook(themeName: string | undefined, themeCSS: string | undefined): Look {
  const look: Look = { ...DEFAULT_LOOK, theme: THEMES.find((t) => t.id === themeName)?.id ?? "default" };
  let css = themeCSS ?? "";
  const marker = css.match(MARKER);
  if (marker) {
    const values = Object.fromEntries(marker[1].trim().split(/\s+/).map((pair) => pair.split("=")));
    for (const key of KEYS) look[key] = known(key, values[key]) ?? look[key];
    css = css.replace(MARKER, "");
  } else {
    const at: Partial<Record<OptionKey, number>> = {};
    for (const [key, value, snippet] of OLD_SNIPPETS) {
      const index = (themeCSS ?? "").indexOf(snippet);
      if (index < 0) continue;
      css = css.split(snippet).join("");
      // Several can be present. The newest choice was written first.
      if (at[key] === undefined || index < at[key]!) {
        at[key] = index;
        look[key] = value;
      }
    }
  }
  look.css = css.trim();
  return look;
}

export function serializeLook(look: Look): { theme_name: string; theme_css: string } {
  const changed = KEYS.filter((key) => look[key] !== DEFAULT_LOOK[key]).map((key) => `${key}=${look[key]}`);
  const marker = changed.length ? `/* relay-look ${changed.join(" ")} */\n` : "";
  return { theme_name: look.theme, theme_css: marker + look.css.trim() };
}
