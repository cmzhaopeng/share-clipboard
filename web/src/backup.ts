import { useSyncExternalStore } from 'react';
import { formatSize } from './format';
import { fileMonth, isVideo, readPhotoDay, readVideoInfo } from './photoInfo';
import {
  MAX_UPLOAD_BYTES,
  UnreadableFileError,
  UploadHttpError,
  abortError,
  forgetUpload,
  identifyByContent,
  isAbortError,
  rememberedUpload,
  requestJSON,
  uploadFile,
} from './uploader';

// Photo backup: sends the phone's photos and videos to 相册备份 in the drive. The server side
// and the rules are in internal/app/drive_backup.go.
//
// A web page may not read the photo library, so the user picks in the system's photo picker,
// as generously as they like. Everything after that runs by itself: each file is compared
// with the server, what it already has is skipped, and the rest is uploaded.
//
// A run takes long, and phones interrupt web pages. So it lives outside React and survives
// switching between 剪贴板 and 网盘; it keeps the screen on; it rides out lost connections;
// and when the phone was locked or another app was in front, which suspends the page, it
// carries on as soon as the page is back. If the system closed the page, picking the photos
// again continues: whatever arrived is skipped.

const HASH_PIECE = 4 * 1024 * 1024; // backupHashPiece in drive_backup.go
const CHECK_BATCH = 200; // at most maxBackupCheck in drive_backup.go
const WORKERS = 3;
const PREVIEW_EDGE = 1600;
const PREVIEW_TIMEOUT_MS = 20_000;
const FIRST_RETRY_MS = 3_000;
const MAX_RETRY_MS = 30_000;
// Attempts at a file that keeps failing, and how many files in a row may fail before the run
// stops to ask.
const MAX_ATTEMPTS = 4;
const MAX_FAILED_IN_A_ROW = 10;
// A few more bytes may get through each time before a connection breaks at the same point.
const SAME_POINT = 64 * 1024;
// No bytes sent for this long when the page comes back: its connections are dead.
const STALLED_MS = 5_000;
const UNFINISHED_KEY = 'shared-clipboard:backup-unfinished';

const UNREADABLE = '手机不再允许读取这个文件，重新选一次即可';
const SIGNED_OUT = '登录已过期，重新登录后点“继续”';

type Entry = {
  file: File;
  hash: string; // "" until compared
  alias: string; // see drive_backup.go; videos only
  takenOn: string;
  month: string;
  uploadId?: string;
  loaded: number; // bytes the server has
  attempts: number;
  from: number; // where the latest attempt began: how much the server had by then
  stuckAt?: number; // the same, for the last attempt that got no proper answer
  // The server was asked to store it, so it may be in the drive even if no answer came.
  submitted: boolean;
  error: string;
};

type Progress = {
  phase: 'idle' | 'comparing' | 'uploading' | 'paused' | 'done';
  // Why the run is waiting or paused, when the user should know.
  notice: string;
  total: number;
  compared: number;
  skipped: number;
  uploaded: number;
  uploadedBytes: number;
  remaining: number;
  remainingBytes: number;
  // Share of the bytes to send that the server has, 0 to 1.
  sent: number;
  secondsLeft: number | null;
  sending: string[];
  failed: { name: string; error: string }[];
  // Backed up earlier and since deleted from the drive by the user; not sent again by itself.
  removed: number;
};

export type BackupState = Progress & {
  // The photo picker was opened and has not delivered anything yet.
  picking: boolean;
  // The screen is being kept on.
  awake: boolean;
};

const idle: Progress = {
  phase: 'idle',
  notice: '',
  total: 0,
  compared: 0,
  skipped: 0,
  uploaded: 0,
  uploadedBytes: 0,
  remaining: 0,
  remainingBytes: 0,
  sent: 0,
  secondsLeft: null,
  sending: [],
  failed: [],
  removed: 0,
};

let progress = idle;
let picking = false;
let run: Run | null = null;
let user = '';
let state: BackupState = { ...idle, picking: false, awake: false };
const listeners = new Set<() => void>();

function emit() {
  state = { ...progress, picking, awake: screenLock !== null };
  listeners.forEach((listener) => listener());
}

// NeedsUser stops the run until the user has done something about it.
class NeedsUser extends Error {}

function hex(buffer: ArrayBuffer): string {
  return Array.from(new Uint8Array(buffer), (byte) => byte.toString(16).padStart(2, '0')).join('');
}

// contentHash matches driveContentHash in drive_backup.go: SHA-256 over the SHA-256 digests
// of successive pieces, so that a large video never has to fit in memory.
async function contentHash(file: File, signal: AbortSignal): Promise<string> {
  const digests: ArrayBuffer[] = [];
  for (let offset = 0; offset < file.size; offset += HASH_PIECE) {
    if (signal.aborted) throw abortError();
    digests.push(await crypto.subtle.digest('SHA-256', await file.slice(offset, offset + HASH_PIECE).arrayBuffer()));
  }
  return hex(await crypto.subtle.digest('SHA-256', await new Blob(digests).arrayBuffer()));
}

async function identify(entry: Entry, signal: AbortSignal) {
  if (isVideo(entry.file)) {
    const info = await readVideoInfo(entry.file);
    entry.takenOn = info.takenOn;
    entry.month = info.month;
    if (info.key) entry.alias = hex(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(info.key)));
  }
  entry.hash = await contentHash(entry.file, signal);
}

function checkBackup(entries: Entry[], signal: AbortSignal) {
  return requestJSON<{ known: string[]; removed: string[] }>('/api/drive/backup/check', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ files: entries.map(({ hash, alias, file }) => ({ hash, alias, size: file.size })) }),
    signal,
  });
}

export type BackupSummary = { count: number; latest: string; availableBytes?: number };

export function backupSummary(signal: AbortSignal): Promise<BackupSummary> {
  return requestJSON<BackupSummary>('/api/drive/backup', { signal });
}

// Computers mostly cannot show the HEIC photos iPhones take, but the phone can: it sends a
// small JPEG along. One at a time, because a decoded photo takes a lot of memory.
let decoding: Promise<unknown> = Promise.resolve();

function makePreview(file: File): Promise<Blob | null> {
  if (/^image\/(jpeg|png|gif|webp)$/.test(file.type) || /\.(jpe?g|png|gif|webp)$/i.test(file.name)) return Promise.resolve(null);
  const timeout = () => new Promise<null>((resolve) => window.setTimeout(() => resolve(null), PREVIEW_TIMEOUT_MS));
  const preview = decoding.then(() => Promise.race([renderPreview(file), timeout()]));
  decoding = preview;
  return preview;
}

async function renderPreview(file: File): Promise<Blob | null> {
  const url = URL.createObjectURL(file);
  try {
    const image = new Image();
    image.src = url;
    await image.decode();
    const scale = Math.min(1, PREVIEW_EDGE / Math.max(image.naturalWidth, image.naturalHeight));
    const canvas = document.createElement('canvas');
    canvas.width = Math.max(1, Math.round(image.naturalWidth * scale));
    canvas.height = Math.max(1, Math.round(image.naturalHeight * scale));
    canvas.getContext('2d')?.drawImage(image, 0, 0, canvas.width, canvas.height);
    const jpeg = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, 'image/jpeg', 0.8));
    canvas.width = 0; // iOS frees canvas memory late otherwise
    return jpeg;
  } catch {
    return null; // this browser cannot show it either
  } finally {
    URL.revokeObjectURL(url);
  }
}

// Bytes sent over the last minute, to estimate how long the rest takes.
class SpeedMeter {
  private sent: { at: number; bytes: number }[] = [];
  lastAt = 0;

  add(bytes: number) {
    this.lastAt = Date.now();
    this.sent.push({ at: this.lastAt, bytes });
  }

  reset() {
    this.sent = [];
  }

  secondsFor(bytes: number): number | null {
    const now = Date.now();
    this.sent = this.sent.filter((entry) => now - entry.at < 60_000);
    const seconds = this.sent.length > 0 ? (now - this.sent[0].at) / 1000 : 0;
    const total = this.sent.reduce((sum, entry) => sum + entry.bytes, 0);
    return seconds >= 5 && total > 0 ? (bytes * seconds) / total : null;
  }
}

function bytesLeft(entries: Iterable<Entry>): number {
  let bytes = 0;
  for (const entry of entries) bytes += entry.file.size - entry.loaded;
  return bytes;
}

class Run {
  private toCompare: Entry[] = [];
  private toUpload: Entry[] = [];
  private active = new Set<Entry>();
  private failed: Entry[] = [];
  private removed: Entry[] = [];
  // Files dealt with in this run, so that one picked twice is sent once.
  private seen = new Set<string>();
  private total = 0;
  private skipped = 0;
  private uploaded = 0;
  private uploadedBytes = 0;
  private failedInARow = 0;
  // Bytes the server can still take, null when it does not say.
  private room: number | null = null;
  private roomWarned = false;
  private notice = '';
  private speed = new SpeedMeter();
  // Set while the loop is at work; aborting it pauses the run.
  private pausing: AbortController | null = null;
  // The loop's current step; aborting it makes the loop begin that step again.
  private step = new AbortController();
  private loops: Promise<void> = Promise.resolve();
  private wake: () => void = () => undefined;
  private publishTimer: number | undefined;

  get running(): boolean {
    return this.pausing !== null;
  }

  get remaining(): number {
    return this.toCompare.length + this.toUpload.length + this.active.size;
  }

  // Whether closing the page now would leave photos behind.
  get unfinished(): boolean {
    return this.remaining + this.failed.length > 0;
  }

  add(files: File[]) {
    const key = (file: File) => `${file.name}:${file.size}`;
    const picked = new Set(files.map(key));
    const before = this.failed.length;
    // One that failed and was picked again is replaced by the new copy.
    this.failed = this.failed.filter((entry) => !picked.has(key(entry.file)));
    this.total += files.length - (before - this.failed.length);
    for (const file of files) {
      this.toCompare.push({ file, hash: '', alias: '', takenOn: '', month: fileMonth(file), loaded: 0, attempts: 0, from: -1, submitted: false, error: '' });
    }
    this.step.abort(); // compare these before uploading on, so that the numbers shown are right
    this.start();
  }

  // again puts files that were set aside back in the queue.
  again(which: 'failed' | 'removed') {
    const entries = this[which];
    this[which] = [];
    for (const entry of entries) {
      entry.error = '';
      entry.attempts = 0;
      entry.stuckAt = undefined;
      // One without a hash was never compared; the others are known to be missing.
      (entry.hash ? this.toUpload : this.toCompare).push(entry);
    }
    this.failedInARow = 0;
    this.step.abort();
    this.start();
  }

  // start carries on with whatever is left. It changes nothing for a run that is at work.
  start() {
    if (!this.pausing) {
      const pausing = new AbortController();
      this.pausing = pausing;
      this.notice = '';
      // A loop that was just paused may still be winding down; two must never run at once.
      this.loops = this.loops.then(() => this.loop(pausing));
    }
    this.publish();
    void updateScreenLock();
  }

  pause(notice = '') {
    this.pausing?.abort();
    this.pausing = null;
    this.notice = notice;
    this.speed.reset();
    this.publish();
    void updateScreenLock();
  }

  // returned is called when the page is visible again, or back online.
  returned() {
    if (!this.running) return;
    this.wake();
    if (Date.now() - this.speed.lastAt > STALLED_MS) {
      this.speed.reset();
      this.step.abort();
    }
  }

  private async loop(pausing: AbortController) {
    let wait = FIRST_RETRY_MS;
    while (this.pausing === pausing && this.remaining > 0) {
      const step = new AbortController();
      const stop = () => step.abort();
      pausing.signal.addEventListener('abort', stop, { once: true });
      this.step = step;
      const settled = this.uploaded + this.failed.length;
      try {
        if (this.toCompare.length > 0) await this.compare(step.signal);
        else await this.upload(step);
        wait = FIRST_RETRY_MS;
      } catch (err) {
        if (this.pausing !== pausing) return;
        if (isAbortError(err)) continue;
        const status = err instanceof UploadHttpError ? err.status : 0;
        if (err instanceof NeedsUser || (status >= 400 && status < 500 && status !== 408 && status !== 429)) {
          this.pause(status === 401 ? SIGNED_OUT : (err as Error).message);
          return;
        }
        if (this.uploaded + this.failed.length > settled) wait = FIRST_RETRY_MS;
        this.notice = status ? '服务器暂时没有响应，稍后会自动接着传' : '网络断了，连上后会自动接着传';
        this.speed.reset();
        this.publish();
        await this.sleep(wait, pausing.signal);
        wait = Math.min(wait * 2, MAX_RETRY_MS);
      } finally {
        pausing.signal.removeEventListener('abort', stop);
      }
    }
    if (this.pausing === pausing) this.pause(); // nothing left: done
  }

  private sleep(ms: number, signal: AbortSignal): Promise<void> {
    return new Promise((resolve) => {
      const timer = window.setTimeout(resolve, ms);
      this.wake = () => {
        window.clearTimeout(timer);
        resolve();
      };
      signal.addEventListener('abort', this.wake, { once: true });
    });
  }

  // compare identifies the next files and asks the server which of them it has.
  private async compare(signal: AbortSignal) {
    const batch = this.toCompare.slice(0, CHECK_BATCH);
    for (const entry of batch) {
      if (entry.hash || entry.error) continue;
      if (entry.file.size > MAX_UPLOAD_BYTES) {
        entry.error = `有 ${formatSize(entry.file.size)}，超过单个文件 2 GB 的上限`;
        continue;
      }
      if (entry.file.size === 0) {
        entry.error = '手机给出的是空文件，重新选一次试试';
        continue;
      }
      try {
        await identify(entry, signal);
      } catch (err) {
        if (isAbortError(err)) throw err;
        entry.error = UNREADABLE;
      }
      this.publishSoon();
    }
    const { known, removed } = await checkBackup(batch.filter((entry) => !entry.error), signal);
    this.notice = '';
    this.toCompare.splice(0, batch.length);
    for (const entry of batch) {
      const identity = entry.alias || entry.hash;
      if (entry.error) this.failed.push(entry);
      else if (known.includes(entry.hash) || this.seen.has(identity)) this.skipped += 1;
      else {
        this.seen.add(identity);
        (removed.includes(entry.hash) ? this.removed : this.toUpload).push(entry);
      }
    }
    this.publish();
  }

  private async upload(step: AbortController) {
    this.room = (await backupSummary(step.signal)).availableBytes ?? null;
    this.notice = '';
    const needed = bytesLeft(this.toUpload);
    if (this.room !== null && needed > this.room && !this.roomWarned) {
      this.roomWarned = true;
      throw new NeedsUser(`这次要传 ${formatSize(needed)}，服务器只能再放 ${formatSize(this.room)}。点“继续”先传放得下的，其余的会列出来。`);
    }
    let problem: unknown = null;
    const worker = async () => {
      while (!step.signal.aborted) {
        const entry = this.toUpload.shift();
        if (!entry) return;
        this.active.add(entry);
        this.publishSoon();
        try {
          if (this.room !== null && bytesLeft(this.active) > this.room) {
            this.fail(entry, '服务器空间不够'); // a smaller one may still fit
          } else {
            await this.send(entry, step.signal);
            this.uploaded += 1;
            this.uploadedBytes += entry.file.size;
            this.failedInARow = 0;
          }
        } catch (err) {
          const affectsRun = this.setAside(entry, err);
          if (affectsRun) {
            problem ??= affectsRun;
            step.abort();
          }
        } finally {
          this.active.delete(entry);
          this.publishSoon();
        }
      }
    };
    await Promise.all(Array.from({ length: WORKERS }, worker));
    if (problem) throw problem;
    if (step.signal.aborted) throw abortError();
  }

  private async send(entry: Entry, signal: AbortSignal) {
    const { file } = entry;
    entry.from = -1;
    identifyByContent(file, entry.hash);
    if (entry.submitted && (await checkBackup([entry], signal)).known.length > 0) {
      forgetUpload(file);
      return;
    }
    const uploadId = await uploadFile(file, {
      uploadId: entry.uploadId ?? rememberedUpload(file) ?? undefined,
      signal,
      retries: 0, // the loop does that, for all workers together
      onUploadId: (id) => {
        entry.uploadId = id;
      },
      onProgress: (loaded) => {
        const more = loaded - entry.loaded;
        entry.loaded = loaded;
        // The first report is where the upload starts from, not something sent just now.
        if (entry.from < 0) entry.from = loaded;
        else if (more > 0) {
          this.speed.add(more);
          if (this.room !== null) this.room -= more;
        }
        this.publishSoon();
      },
    });
    const form = new FormData();
    if (!isVideo(file)) {
      entry.takenOn = await readPhotoDay(file).catch(() => '');
      if (entry.takenOn) entry.month = entry.takenOn.slice(0, 7);
      const preview = await makePreview(file);
      if (preview) form.set('preview', preview, 'preview.jpg');
    }
    form.set('uploadId', uploadId);
    form.set('hash', entry.hash);
    form.set('alias', entry.alias);
    form.set('month', entry.month);
    form.set('takenOn', entry.takenOn);
    entry.submitted = true;
    const answer = await requestJSON<{ availableBytes?: number }>('/api/drive/backup/files', { method: 'POST', body: form, signal });
    this.room = answer.availableBytes ?? null;
    forgetUpload(file);
  }

  // setAside deals with a file that was not sent: it fails for good, or goes back in the
  // queue. It returns the error when that is about the run (no connection, signed out,
  // server restarting) and not about this file. One bad file must never hold up the rest.
  private setAside(entry: Entry, err: unknown): unknown {
    if (err instanceof UnreadableFileError) {
      this.fail(entry, UNREADABLE);
      return null;
    }
    const status = err instanceof UploadHttpError ? err.status : 0;
    const refused = status >= 400 && status < 500 && ![401, 408, 429].includes(status);
    // Every step begins with an answer from the server. So when a file then gets none, or an
    // error, time and again at about the same point, that has something to do with the file.
    const noAnswer = !refused && status !== 401 && !isAbortError(err);
    const stuck = noAnswer && entry.stuckAt !== undefined && entry.from - entry.stuckAt < SAME_POINT;
    if (noAnswer) entry.stuckAt = entry.from;
    if (refused) {
      // What was sent so far is lost or damaged: start this file over.
      forgetUpload(entry.file);
      entry.uploadId = undefined;
      entry.loaded = 0;
    }
    if (refused || stuck || status === 500) {
      entry.attempts += 1;
      if (entry.attempts >= MAX_ATTEMPTS) {
        this.fail(entry, status ? (err as Error).message : '试了几次都传不上去');
        this.failedInARow += 1;
        if (this.failedInARow < MAX_FAILED_IN_A_ROW) return null;
        this.failedInARow = 0;
        return new NeedsUser(`连续 ${MAX_FAILED_IN_A_ROW} 个文件没传上去，先停下来了。原因：${entry.error}`);
      }
    }
    if (stuck) this.toUpload.push(entry); // let the others go first
    else this.toUpload.unshift(entry); // finish what was begun before starting others
    return refused ? null : err;
  }

  private fail(entry: Entry, error: string) {
    entry.error = error;
    this.failed.push(entry);
    this.seen.delete(entry.alias || entry.hash);
  }

  private publishSoon() {
    this.publishTimer ??= window.setTimeout(() => this.publish(), 250);
  }

  private publish() {
    window.clearTimeout(this.publishTimer);
    this.publishTimer = undefined;
    if (run !== this) return;
    const waiting = [...this.toUpload, ...this.active];
    const remainingBytes = bytesLeft(waiting);
    const sentBytes = waiting.reduce((sum, entry) => sum + entry.loaded, this.uploadedBytes);
    rememberUnfinished(this.remaining + this.failed.length);
    let phase: Progress['phase'] = this.remaining > 0 ? 'paused' : 'done';
    if (this.running) phase = this.toCompare.length > 0 ? 'comparing' : 'uploading';
    progress = {
      phase,
      notice: this.notice,
      total: this.total,
      compared: this.total - this.toCompare.filter((entry) => !entry.hash && !entry.error).length,
      skipped: this.skipped,
      uploaded: this.uploaded,
      uploadedBytes: this.uploadedBytes,
      remaining: this.remaining,
      remainingBytes,
      sent: sentBytes + remainingBytes > 0 ? sentBytes / (sentBytes + remainingBytes) : 0,
      secondsLeft: phase === 'uploading' ? this.speed.secondsFor(remainingBytes) : null,
      sending: [...this.active].map((entry) => entry.file.name),
      failed: this.failed.map((entry) => ({ name: entry.file.name, error: entry.error })),
      removed: this.removed.length,
    };
    emit();
  }
}

// The screen is kept on while photos are being picked or sent: a phone that locks suspends
// the page. Browsers want the first request to come from a tap, take the lock back whenever
// the page is hidden, and may not have it at all (iOS before 16.4, home-screen apps before
// 18.4); the panel then asks the user to turn auto-lock off.
let screenLock: WakeLockSentinel | null = null;
let askingForLock = false;

async function updateScreenLock() {
  const needed = () => picking || Boolean(run?.running);
  if (!needed()) {
    void screenLock?.release();
    return;
  }
  if (screenLock || askingForLock || document.visibilityState !== 'visible') return;
  askingForLock = true;
  try {
    const lock = await navigator.wakeLock.request('screen');
    if (!needed()) {
      void lock.release();
      return;
    }
    screenLock = lock;
    lock.addEventListener('release', () => {
      screenLock = null;
      emit();
    });
    emit();
  } catch {
    // state.awake stays false
  } finally {
    askingForLock = false;
  }
}

document.addEventListener('visibilitychange', () => {
  if (document.visibilityState !== 'visible') return;
  run?.returned();
  void updateScreenLock();
});
document.addEventListener('click', () => void updateScreenLock());
window.addEventListener('online', () => run?.returned());
window.addEventListener('beforeunload', (event) => {
  if (run?.running) event.preventDefault();
});

// How many files are left is kept outside the page, to remind the user after it was closed.
let remembered = '';

function rememberUnfinished(count: number) {
  const reminder = JSON.stringify({ user, count });
  if (reminder === remembered) return;
  remembered = reminder;
  try {
    if (count > 0) localStorage.setItem(UNFINISHED_KEY, reminder);
    else localStorage.removeItem(UNFINISHED_KEY);
  } catch {
    // only a reminder
  }
}

// leftFromLastTime is the number of files name's last backup did not get to.
export function leftFromLastTime(name: string): number {
  try {
    const saved = JSON.parse(localStorage.getItem(UNFINISHED_KEY) || 'null');
    return saved?.user === name ? Number(saved.count) || 0 : 0;
  } catch {
    return 0;
  }
}

// pickerOpened must be called in the tap that opens the photo picker. The phone may need
// minutes to hand over what was picked, so the screen has to stay on from here.
export function pickerOpened() {
  picking = true;
  emit();
  void updateScreenLock();
}

// pickerClosed takes what was picked, nothing if the user cancelled.
export function pickerClosed(files: File[]) {
  picking = false;
  if (files.length > 0) {
    if (!run?.unfinished) run = new Run();
    run.add(files);
  }
  emit();
  void updateScreenLock();
}

export function pauseBackup() {
  run?.pause();
}

export function resumeBackup() {
  run?.start();
}

export function retryFailed() {
  run?.again('failed');
}

export function sendRemoved() {
  run?.again('removed');
}

function dropRun() {
  const old = run;
  run = null;
  old?.pause();
  progress = idle;
  emit();
}

// closeBackup ends the run, whether it is finished or not.
export function closeBackup() {
  dropRun();
  rememberUnfinished(0);
}

// setBackupUser tells who is signed in, "" for nobody. Photos one user picked must never end
// up in the drive of the next one to sign in on the same page.
export function setBackupUser(name: string) {
  if (!name) {
    if (run?.running) run.pause(SIGNED_OUT);
    return;
  }
  if (user && user !== name) dropRun();
  user = name;
}

// backupUnfinished says whether reloading the page now would interrupt a backup.
export function backupUnfinished(): boolean {
  return Boolean(run?.unfinished);
}

export function useBackup(): BackupState {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    () => state,
  );
}
