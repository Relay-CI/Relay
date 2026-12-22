"use client";

import { createContext, useContext, useEffect, useRef, useState, useCallback } from "react";
import { getPublicTheme } from "@/lib/api";
import { buildThemeCSS, BUILT_IN_THEMES } from "@/lib/themes";

export type ColorMode = "light" | "dark" | "system";

interface ThemeContextValue {
  themeName: string;
  customCSS: string;
  mode: ColorMode;
  resolvedMode: "light" | "dark";
  setMode: (mode: ColorMode) => void;
  /** Preview a theme live without persisting. Pass "" to revert to server state. */
  previewTheme: (name: string, css?: string) => void;
  /** Clear preview and revert to last saved server theme. */
  clearPreview: () => void;
}

const ThemeContext = createContext<ThemeContextValue>({
  themeName: "default",
  customCSS: "",
  mode: "dark",
  resolvedMode: "dark",
  setMode: () => {},
  previewTheme: () => {},
  clearPreview: () => {},
});

export function useTheme() {
  return useContext(ThemeContext);
}

export function ThemeProvider({ children }: { children: React.ReactNode }) {
  const [serverThemeName, setServerThemeName] = useState("default");
  const [serverCustomCSS, setServerCustomCSS] = useState("");
  const [previewName, setPreviewName] = useState<string | null>(null);
  const [previewCSS, setPreviewCSS] = useState<string | null>(null);
  const [mode, setModeState] = useState<ColorMode>("dark");
  // False until the saved mode is read, so the default never replaces it.
  const [modeLoaded, setModeLoaded] = useState(false);
  const [resolvedMode, setResolvedMode] = useState<"light" | "dark">("dark");
  const styleRef = useRef<HTMLStyleElement | null>(null);

  const activeName = previewName ?? serverThemeName;
  const activeCSS = previewCSS ?? serverCustomCSS;

  // Fetch theme from server once on mount
  useEffect(() => {
    getPublicTheme()
      .then((data) => {
        setServerThemeName(data.theme_name ?? "default");
        setServerCustomCSS(data.theme_css ?? "");
      })
      .catch(() => {
        // Server unreachable or unauthenticated — use defaults
      });
  }, []);

  useEffect(() => {
    const saved = window.localStorage.getItem("relay-color-mode");
    if (saved === "light" || saved === "dark" || saved === "system") {
      setModeState(saved);
    }
    setModeLoaded(true);
  }, []);

  useEffect(() => {
    if (!modeLoaded) return;
    const media = window.matchMedia("(prefers-color-scheme: dark)");
    const apply = () => {
      // The Light preset only recolors part of the page over dark mode.
      const next = activeName === "light" ? "light" : mode === "system" ? (media.matches ? "dark" : "light") : mode;
      setResolvedMode(next);
      document.documentElement.dataset.colorMode = next;
      document.documentElement.classList.toggle("dark", next === "dark");
      document.documentElement.style.colorScheme = next;
    };
    apply();
    media.addEventListener("change", apply);
    return () => media.removeEventListener("change", apply);
  }, [mode, modeLoaded, activeName]);

  const setMode = useCallback((next: ColorMode) => {
    window.localStorage.setItem("relay-color-mode", next);
    setModeState(next);
  }, []);

  // Inject/update the <style> tag whenever active theme changes

  useEffect(() => {
    const css = buildThemeCSS(activeName, activeCSS);
    if (!styleRef.current) {
      const el = document.createElement("style");
      el.id = "relay-theme";
      document.head.appendChild(el);
      styleRef.current = el;
    }
    styleRef.current.textContent = css;
  }, [activeName, activeCSS]);

  const previewTheme = useCallback((name: string, css = "") => {
    setPreviewName(name || null);
    setPreviewCSS(css || null);
  }, []);

  const clearPreview = useCallback(() => {
    setPreviewName(null);
    setPreviewCSS(null);
  }, []);

  return (
    <ThemeContext.Provider
      value={{
        themeName: serverThemeName,
        customCSS: serverCustomCSS,
        mode,
        resolvedMode,
        setMode,
        previewTheme,
        clearPreview,
      }}
    >
      {children}
    </ThemeContext.Provider>
  );
}

/**
 * Refresh the ThemeProvider's server state after saving new theme settings.
 * Called from server-settings after a successful save so the theme
 * updates immediately without a full page reload.
 */
export function refreshThemeFromServer(
  name: string,
  css: string,
  ctx: ThemeContextValue,
) {
  // Clear any active preview so the saved theme takes effect
  ctx.clearPreview();
  // The provider will re-read from server on next mount; for immediate update
  // we also apply the preset+custom CSS directly via previewTheme, then mark it
  // as the "saved" state by clearing preview after a tick so the style stays.
  //
  // Simpler: just apply it as a preview — the user will see it immediately.
  // The next page load will re-fetch from server and apply the same CSS.
  ctx.previewTheme(name, css);
}

// Re-export so consumers don't need to import themes.ts separately
export { BUILT_IN_THEMES };
