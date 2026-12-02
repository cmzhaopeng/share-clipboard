// Appearance preferences (theme, accent color, text size), stored per device. They are applied
// as data attributes on <html>; styles.css maps each one to a set of color tokens. index.html
// applies the saved choice before the first paint, so there is no flash of the wrong theme.

export type ThemeId = 'auto' | 'light' | 'dark' | 'sepia' | 'midnight' | 'oled';
export type AccentId = 'clay' | 'blue' | 'indigo' | 'green' | 'violet' | 'rose' | 'graphite';
export type TextSize = 'normal' | 'large';

export type Appearance = {
  theme: ThemeId;
  accent: AccentId;
  size: TextSize;
};

const STORAGE_KEY = 'shared-clipboard:appearance';

export const defaultAppearance: Appearance = { theme: 'sepia', accent: 'clay', size: 'normal' };

// Swatch colors only drive the previews in the settings sheet; the real values live in styles.css.
export const themes: { id: ThemeId; label: string; bg: string; surface: string; text: string }[] = [
  { id: 'auto', label: '跟随系统', bg: 'linear-gradient(135deg, #f5f3ee 50%, #1b1a18 50%)', surface: 'transparent', text: '#8a8478' },
  { id: 'light', label: '纸白', bg: '#f5f3ee', surface: '#fffefb', text: '#24211c' },
  { id: 'sepia', label: '护眼米黄', bg: '#efe5cf', surface: '#f7efdc', text: '#3a2f21' },
  { id: 'dark', label: '暖墨', bg: '#1b1a18', surface: '#262522', text: '#ece8e1' },
  { id: 'midnight', label: '午夜蓝', bg: '#0b1120', surface: '#131c31', text: '#e2e8f0' },
  { id: 'oled', label: '纯黑', bg: '#000000', surface: '#141414', text: '#f2f2f2' },
];

export const accents: { id: AccentId; label: string; color: string }[] = [
  { id: 'clay', label: '陶土', color: '#c4633f' },
  { id: 'blue', label: '湖蓝', color: '#2f6fd0' },
  { id: 'indigo', label: '靛青', color: '#5157cf' },
  { id: 'green', label: '松绿', color: '#2e8058' },
  { id: 'violet', label: '紫藤', color: '#7d52c4' },
  { id: 'rose', label: '玫瑰', color: '#c4466f' },
  { id: 'graphite', label: '石墨', color: '#5b5750' },
];

function isOneOf<T extends string>(value: unknown, options: { id: T }[]): value is T {
  return options.some((option) => option.id === value);
}

export function loadAppearance(): Appearance {
  try {
    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}');
    return {
      theme: isOneOf(saved.theme, themes) ? saved.theme : defaultAppearance.theme,
      accent: isOneOf(saved.accent, accents) ? saved.accent : defaultAppearance.accent,
      size: saved.size === 'large' ? 'large' : 'normal',
    };
  } catch {
    return defaultAppearance;
  }
}

export function saveAppearance(appearance: Appearance) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(appearance));
  } catch {
    // Without storage the choice simply lasts until the page is closed.
  }
}

const darkQuery = typeof window !== 'undefined' && window.matchMedia ? window.matchMedia('(prefers-color-scheme: dark)') : null;

function resolvedTheme(theme: ThemeId): Exclude<ThemeId, 'auto'> {
  if (theme !== 'auto') return theme;
  return darkQuery?.matches ? 'dark' : 'light';
}

export function applyAppearance(appearance: Appearance) {
  const root = document.documentElement;
  root.dataset.theme = resolvedTheme(appearance.theme);
  root.dataset.accent = appearance.accent;
  root.dataset.size = appearance.size;
  // Match the browser chrome (and the iOS status bar area) to the page background.
  const background = getComputedStyle(root).getPropertyValue('--bg').trim();
  if (background) {
    document.querySelectorAll('meta[name="theme-color"]').forEach((meta) => meta.setAttribute('content', background));
  }
}

// Keeps "跟随系统" in step with the system's light/dark switch.
export function followSystemTheme(current: () => Appearance): () => void {
  if (!darkQuery) return () => undefined;
  const onChange = () => {
    if (current().theme === 'auto') applyAppearance(current());
  };
  darkQuery.addEventListener('change', onChange);
  return () => darkQuery.removeEventListener('change', onChange);
}
