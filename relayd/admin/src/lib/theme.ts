// Colour mode is a choice of this device. The rest of the look is saved on the
// server as `theme_name` and `theme_css`, shared by everyone who signs in.
import { useEffect, useState } from "preact/hooks";
import { getPublicTheme } from "./api.ts";
import { DEFAULT_LOOK, parseLook, type Look } from "./look.ts";

export type ColorMode = "system" | "light" | "dark";

const MODE_KEY = "relay-color-mode";
const THEME_KEY = "relay:theme";
const media = window.matchMedia("(prefers-color-scheme: dark)");

let mode: ColorMode = "dark";
try {
  const saved = localStorage.getItem(MODE_KEY);
  if (saved === "light" || saved === "dark" || saved === "system") mode = saved;
} catch {
  // Storage is blocked: keep the default.
}
let saved: Look = DEFAULT_LOOK;
let preview: Look | null = null;
const listeners = new Set<() => void>();

function apply() {
  const look = preview ?? saved;
  const root = document.documentElement;
  const resolved = look.theme === "light" ? "light" : mode === "system" ? (media.matches ? "dark" : "light") : mode;
  root.dataset.colorMode = resolved;
  for (const key of ["theme", "font", "radius", "density", "sidebar"] as const) root.dataset[key] = look[key];
  let style = document.getElementById("relay-theme");
  if (!style) {
    style = document.createElement("style");
    style.id = "relay-theme";
    document.head.appendChild(style);
  }
  if (style.textContent !== look.css) style.textContent = look.css;
  document.querySelector('meta[name="theme-color"]')?.setAttribute("content", getComputedStyle(root).getPropertyValue("--relay-bg").trim());
  for (const fn of [...listeners]) fn();
}

media.addEventListener("change", apply);

export async function loadTheme(): Promise<void> {
  const data = await getPublicTheme();
  setSavedLook(parseLook(data.theme_name, data.theme_css));
}

export function setSavedLook(look: Look) {
  saved = look;
  try {
    localStorage.setItem(THEME_KEY, JSON.stringify({ ...look, css: undefined }));
  } catch {
    // The look is applied again after the next load.
  }
  apply();
}

export function previewLook(look: Look | null) {
  preview = look;
  apply();
}

export function setColorMode(next: ColorMode) {
  mode = next;
  try {
    localStorage.setItem(MODE_KEY, next);
  } catch {
    // Applies to this visit only.
  }
  apply();
}

export function useTheme() {
  const [, bump] = useState(0);
  useEffect(() => {
    const fn = () => bump((n) => n + 1);
    listeners.add(fn);
    return () => void listeners.delete(fn);
  }, []);
  return { mode, saved };
}
