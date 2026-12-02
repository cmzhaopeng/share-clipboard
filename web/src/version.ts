// A build is identified by its hashed entry script (/assets/index-<hash>.js). Home-screen web
// apps on iOS resume a suspended page instead of reloading it, so after a deploy they keep
// running the old build until we notice the server has a different one.

const ENTRY = /\/assets\/index-[\w-]+\.js/;

function runningEntry(): string | null {
  const script = document.querySelector<HTMLScriptElement>('script[type="module"][src*="/assets/index-"]');
  return script ? (new URL(script.src, location.href).pathname.match(ENTRY)?.[0] ?? null) : null;
}

export async function newerBuildAvailable(): Promise<boolean> {
  const running = runningEntry();
  if (!running) return false; // dev server, or an unexpected page shape
  try {
    const response = await fetch('/', { cache: 'no-store', credentials: 'include' });
    if (!response.ok) return false;
    const latest = (await response.text()).match(ENTRY)?.[0];
    return Boolean(latest && latest !== running);
  } catch {
    return false;
  }
}

// Reloading for a new build is held back right after a photo/file picker was opened (iOS sends
// the page to the background while it is open, and a reload on return would drop the picked
// files), and happens at most once per RELOAD_GAP so a page that keeps seeing a different
// build can never fall into a reload loop. When held back, the caller offers a banner instead.
const RELOAD_KEY = 'shared-clipboard:auto-reload-at';
const RELOAD_GAP = 10 * 60_000;
const PICKER_GRACE = 2 * 60_000;
let pickerOpenedAt = 0;

export function notePickerOpened() {
  pickerOpenedAt = Date.now();
}

export function mayAutoReload(): boolean {
  if (Date.now() - pickerOpenedAt < PICKER_GRACE) return false;
  let last = 0;
  try {
    last = Number(localStorage.getItem(RELOAD_KEY)) || 0;
  } catch {
    // no storage: allow it, the gap check just can't be remembered
  }
  return Date.now() - last >= RELOAD_GAP;
}

export function autoReload() {
  try {
    localStorage.setItem(RELOAD_KEY, String(Date.now()));
  } catch {
    // ignore
  }
  window.location.reload();
}
