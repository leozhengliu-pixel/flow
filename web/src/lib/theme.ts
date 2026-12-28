/**
 * Interface theme resolution.
 *
 * Precedence (highest → lowest):
 * 1. Authoritative account settings — REST `UserSettings.interfaceTheme`
 *    from workspace bootstrap or `GET|PATCH /api/account/settings`.
 *    An explicit choice always wins and updates the cache.
 * 2. localStorage `flow.theme` — first-paint cache used by `index.html` and
 *    `initializeTheme()` before account settings arrive. Also retained when
 *    account settings only carry the default "System preference", so a
 *    Light/Dark choice (Preferences or cache) is not clobbered on bootstrap.
 * 3. System color scheme — when both account and cache say system.
 *
 * Preferences UI calls {@link applyTheme} (authoritative write-through).
 * Bootstrap / OAuth call {@link applyAccountTheme} which reconciles (2) vs (1).
 */
import { applyGeneratedTheme, clearGeneratedTheme } from "./theme/theme-apply";
import { resolveThemeVariant, themeFromSettings } from "./theme/theme-variants";

export type ResolvedTheme = "light" | "dark";

export interface ThemeSettings {
  interfaceTheme?: string;
  lightTheme?: string;
  darkTheme?: string;
}

const STORAGE_KEY = "flow.theme";
export const THEME_CHANGE_EVENT = "flow-theme-change";

const CANONICAL = {
  light: "Light",
  dark: "Dark",
  system: "System preference",
} as const;

// Keep a deliberate choice distinct from the initial "System preference" and
// its aliases so a pending cache sync against the default cannot match it.
export const EXPLICIT_SYSTEM_THEME = "Follow system";

const media = window.matchMedia("(prefers-color-scheme: dark)");

let currentSettings: ThemeSettings = readStoredSettings();
let printing = false;

function readStoredSettings(): ThemeSettings {
  try {
    return JSON.parse(window.localStorage.getItem(STORAGE_KEY) || "{}") as ThemeSettings;
  } catch {
    return {};
  }
}

/** Exported for bootstrap reconcile tests and callers that need the cache. */
export function readThemeSettings(): ThemeSettings {
  return { ...currentSettings };
}

function normalizePreference(value?: string): "light" | "dark" | "system" {
  const preference = value?.trim().toLowerCase();
  if (preference === "light" || preference === "dark") return preference;
  return "system";
}

function canonicalizeInterfaceTheme(value?: string): string {
  const preference = normalizePreference(value);
  if (preference === "light") return CANONICAL.light;
  if (preference === "dark") return CANONICAL.dark;
  if (value === EXPLICIT_SYSTEM_THEME) return CANONICAL.system;
  if (value?.trim()) return value.trim();
  return CANONICAL.system;
}

function resolveTheme(settings: ThemeSettings): ResolvedTheme {
  const preference = normalizePreference(settings.interfaceTheme);
  if (preference === "light" || preference === "dark") return preference;
  return media.matches ? "dark" : "light";
}

function resolveVariant(settings: ThemeSettings, theme: ResolvedTheme) {
  return resolveThemeVariant(theme, settings.lightTheme, settings.darkTheme).variant;
}

const LIGHT_STATIC_TOKENS = ["--theme-surface-1", "--theme-surface-2", "--theme-border", "--theme-border-strong", "--theme-text-primary"];

function syncRoot(settings: ThemeSettings) {
  if (printing) settings = { interfaceTheme: CANONICAL.light, lightTheme: "Light" };
  const theme = resolveTheme(settings);
  const root = document.documentElement;
  const preference = normalizePreference(settings.interfaceTheme);
  const variant = resolveVariant(settings, theme);
  if (root.dataset.theme !== theme) root.dataset.theme = theme;
  if (root.dataset.themePreference !== preference) root.dataset.themePreference = preference;
  if (root.dataset.themeVariant !== variant) root.dataset.themeVariant = variant;
  if (root.style.colorScheme !== theme) root.style.colorScheme = theme;
  try {
    const generated = themeFromSettings(theme, settings.lightTheme, settings.darkTheme);
    // The standard light theme keeps the surface and border tokens from
    // tokens.css: Flow uses these names for popovers, controls and fields,
    // where the generated palette's shade and hover values render too dark.
    // Primary text stays the base label colour (lch 19.588): the palette's title colour is
    // reserved for list titles, which read it from --bright.
    applyGeneratedTheme(generated, root, variant === "light" ? LIGHT_STATIC_TOKENS : undefined);
    if (variant === "light") {
      for (const cssVar of LIGHT_STATIC_TOKENS) root.style.removeProperty(cssVar);
    }
  } catch {
    // Fall back to static tokens.css if generation fails.
    clearGeneratedTheme(root);
  }
  window.dispatchEvent(new CustomEvent(THEME_CHANGE_EVENT, { detail: theme }));
}

function persist(settings: ThemeSettings) {
  currentSettings = settings;
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(currentSettings));
  } catch {
    // The DOM theme still applies when browser storage is unavailable.
  }
  syncRoot(currentSettings);
}

function normalizeThemeSettings(settings: ThemeSettings): ThemeSettings {
  return {
    interfaceTheme: canonicalizeInterfaceTheme(settings.interfaceTheme),
    lightTheme: settings.lightTheme?.trim() || "Light",
    darkTheme: settings.darkTheme?.trim() || "Dark",
  };
}

/**
 * Reconcile account settings with the first-paint cache.
 * Only the default System preference yields to an explicit cache.
 */
export function reconcileThemeSettings(account: ThemeSettings, cached: ThemeSettings = currentSettings): ThemeSettings {
  const accountPreference = normalizePreference(account.interfaceTheme);
  const cachedPreference = normalizePreference(cached.interfaceTheme);
  if (accountPreference !== "system" || account.interfaceTheme === EXPLICIT_SYSTEM_THEME) {
    return normalizeThemeSettings({
      interfaceTheme: account.interfaceTheme,
      lightTheme: account.lightTheme ?? cached.lightTheme,
      darkTheme: account.darkTheme ?? cached.darkTheme,
    });
  }
  if (cachedPreference === "light" || cachedPreference === "dark") {
    return normalizeThemeSettings({
      interfaceTheme: cached.interfaceTheme,
      lightTheme: account.lightTheme ?? cached.lightTheme,
      darkTheme: account.darkTheme ?? cached.darkTheme,
    });
  }
  return normalizeThemeSettings({
    interfaceTheme: account.interfaceTheme || cached.interfaceTheme || CANONICAL.system,
    lightTheme: account.lightTheme ?? cached.lightTheme,
    darkTheme: account.darkTheme ?? cached.darkTheme,
  });
}

export function initializeTheme() {
  currentSettings = readStoredSettings();
  syncRoot(normalizeThemeSettings(currentSettings));
  // Use the standard light tokens on paper without saving a new preference.
  const paper = window.matchMedia("print");
  const restore = () => {
    if (!printing) return;
    printing = false;
    syncRoot(currentSettings);
  };
  window.addEventListener("beforeprint", () => { printing = true; syncRoot(currentSettings); });
  window.addEventListener("afterprint", restore);
  paper.addEventListener("change", event => { if (!event.matches) restore(); });
  window.addEventListener("focus", () => { if (!paper.matches) restore(); });
  media.addEventListener("change", () => {
    if (normalizePreference(currentSettings.interfaceTheme) === "system") syncRoot(currentSettings);
  });
}

/** Authoritative apply (Preferences). Always write-through to the cache. */
export function applyTheme(settings: ThemeSettings) {
  persist(normalizeThemeSettings({
    interfaceTheme: settings.interfaceTheme || currentSettings.interfaceTheme || CANONICAL.system,
    lightTheme: settings.lightTheme || currentSettings.lightTheme || "Light",
    darkTheme: settings.darkTheme || currentSettings.darkTheme || "Dark",
  }));
}

/**
 * Apply theme after account settings load (bootstrap / OAuth).
 * Preserves an explicit Light/Dark cache when the account still has its default.
 * Returns the settings that were applied (callers may PATCH when cache won).
 */
export function applyAccountTheme(account: ThemeSettings): ThemeSettings {
  const next = reconcileThemeSettings(account, currentSettings);
  persist(next);
  return next;
}

export function getResolvedTheme(): ResolvedTheme {
  return document.documentElement.dataset.theme === "light" ? "light" : "dark";
}

export function themeNeedsAccountSync(account: ThemeSettings, applied: ThemeSettings): boolean {
  return normalizePreference(account.interfaceTheme) !== normalizePreference(applied.interfaceTheme);
}
