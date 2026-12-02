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
