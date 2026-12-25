// Resumable chunked uploads against /api/uploads (see internal/app/uploads.go).
// Each file is sent in CHUNK_SIZE pieces; after a network error the client asks the
// server how many bytes it has and continues from there. The upload id is remembered in
// localStorage per file (name + size + mtime), so re-selecting the same file after a
// page reload resumes too.

export const CHUNK_SIZE = 2 * 1024 * 1024;
// Files one clipboard item can carry; matches maxItemUploads in internal/app/uploads.go.
export const MAX_ITEM_FILES = 100;
// For the photo buttons. Naming HEIC explicitly lets iOS hand over the original instead of
// converting every picked photo to JPEG first (the server converts HEIC itself).
export const PHOTO_ACCEPT = 'image/heic,image/heif,image/*,video/*';
// Largest file the server takes; matches maxUploadBytes in internal/app/uploads.go.
export const MAX_UPLOAD_BYTES = 2 * 1024 * 1024 * 1024;
const MAX_RETRIES = 6;
const CHUNK_TIMEOUT_MS = 120_000;

export type UploadStatus = {
  id: string;
  name: string;
  size: number;
  mimeType: string;
  offset: number;
  complete: boolean;
};

export class UploadHttpError extends Error {
  constructor(message: string, readonly status: number, readonly offset?: number) {
    super(message);
  }
}

// Content hashes of files whose contents are known (photo backup). iOS hands out a fresh copy
// of a photo each time it is picked, so its modification time cannot be relied on.
const contentHashes = new WeakMap<File, string>();

export function identifyByContent(file: File, hash: string) {
  contentHashes.set(file, hash);
}

function resumeKey(file: File): string {
  const hash = contentHashes.get(file);
  return hash ? `upload-resume:${hash}` : `upload-resume:${file.name}:${file.size}:${file.lastModified}`;
}

function rememberUpload(file: File, id: string) {
  try {
    localStorage.setItem(resumeKey(file), id);
  } catch {
    // resume after reload is a convenience; ignore storage failures
  }
}

export function rememberedUpload(file: File): string | null {
  try {
    return localStorage.getItem(resumeKey(file));
  } catch {
    return null;
  }
}

export function forgetUpload(file: File) {
  try {
    localStorage.removeItem(resumeKey(file));
  } catch {
    // ignore
  }
}

async function errorFrom(response: Response): Promise<UploadHttpError> {
  let message = `请求失败：${response.status}`;
  let offset: number | undefined;
  try {
    const data = await response.json();
    if (typeof data?.error === 'string') message = data.error;
    if (typeof data?.offset === 'number') offset = data.offset;
  } catch {
    // ignore
  }
  return new UploadHttpError(message, response.status, offset);
}

// requestJSON is fetch whose failures carry the HTTP status, which tells a refused request
// from a server that is having trouble.
export async function requestJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const response = await fetch(url, { credentials: 'include', ...init });
  if (!response.ok) throw await errorFrom(response);
  return (await response.json()) as T;
}

function startUpload(file: File, signal: AbortSignal): Promise<UploadStatus> {
  return requestJSON<UploadStatus>('/api/uploads', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name: file.name, size: file.size, mimeType: file.type }),
    signal,
  });
}

async function getUpload(id: string, signal?: AbortSignal): Promise<UploadStatus | null> {
  const response = await fetch(`/api/uploads/${encodeURIComponent(id)}`, { credentials: 'include', signal });
  if (response.status === 404) return null;
  if (!response.ok) throw await errorFrom(response);
  return (await response.json()) as UploadStatus;
}

// discardUpload drops a partial upload on the server (best effort) and forgets it locally.
export async function discardUpload(file: File, id?: string) {
  forgetUpload(file);
  if (!id) return;
  try {
    await fetch(`/api/uploads/${encodeURIComponent(id)}`, { method: 'DELETE', credentials: 'include' });
  } catch {
    // the server expires abandoned uploads on its own
  }
}

// findResumableUpload returns the server-side progress of an earlier upload of this file, if any.
export async function findResumableUpload(file: File): Promise<UploadStatus | null> {
  const id = rememberedUpload(file);
  if (!id) return null;
  try {
    const status = await getUpload(id);
    if (!status || status.size !== file.size) {
      forgetUpload(file);
      return null;
    }
    return status;
  } catch {
    return null;
  }
}

export function abortError(): DOMException {
  return new DOMException('上传已暂停', 'AbortError');
}

export function isAbortError(err: unknown): boolean {
  return err instanceof DOMException && err.name === 'AbortError';
}

// XHR rather than fetch: only XHR reports upload progress.
function putChunk(id: string, offset: number, chunk: Blob, onProgress: (sent: number) => void, signal: AbortSignal): Promise<UploadStatus> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) {
      reject(abortError());
      return;
    }
    const xhr = new XMLHttpRequest();
    const onAbort = () => xhr.abort();
    signal.addEventListener('abort', onAbort, { once: true });
    const done = () => signal.removeEventListener('abort', onAbort);
    xhr.open('PUT', `/api/uploads/${encodeURIComponent(id)}`);
    xhr.withCredentials = true;
    xhr.timeout = CHUNK_TIMEOUT_MS;
    xhr.setRequestHeader('Upload-Offset', String(offset));
    xhr.setRequestHeader('Content-Type', 'application/offset+octet-stream');
    xhr.upload.onprogress = (event) => onProgress(event.loaded);
    xhr.onload = () => {
      done();
      let data: { error?: string; offset?: number } & Partial<UploadStatus> = {};
      try {
        data = JSON.parse(xhr.responseText);
      } catch {
        // ignore
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        resolve(data as UploadStatus);
      } else {
        reject(new UploadHttpError(data.error || `请求失败：${xhr.status}`, xhr.status, typeof data.offset === 'number' ? data.offset : undefined));
      }
    };
    xhr.onerror = () => {
      done();
      reject(new Error('网络连接中断'));
    };
    xhr.ontimeout = () => {
      done();
      reject(new Error('上传超时'));
    };
    xhr.onabort = () => {
      done();
      reject(abortError());
    };
    xhr.send(chunk);
  });
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) {
      reject(abortError());
      return;
    }
    const timer = window.setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      window.clearTimeout(timer);
      reject(abortError());
    };
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

function retryable(err: unknown): boolean {
  if (!(err instanceof UploadHttpError)) return true; // network error or timeout
  return err.status >= 500 || err.status === 408 || err.status === 429;
}

type UploadOptions = {
  uploadId?: string;
  signal: AbortSignal;
  onUploadId?: (id: string) => void;
  onProgress?: (loaded: number) => void;
  // How often to retry a failed chunk before giving up: 0 for callers that do it themselves.
  retries?: number;
};

// uploadFile sends file to the server, resuming uploadId when it still exists, and
// returns the id of the finished upload. Transient failures are retried with backoff.
// UnreadableFileError: the browser cannot read the file at all, typically a folder dropped
// onto the page or a file deleted after it was picked. Retrying cannot help.
export class UnreadableFileError extends Error {
  constructor(readonly fileName: string) {
    super(`无法读取“${fileName}”，可能是文件夹或已被移动/删除`);
  }
}

async function ensureReadable(file: File) {
  try {
    // Reading one byte is enough to fail for a folder or a vanished file.
    await file.slice(0, Math.min(1, file.size) || 1).arrayBuffer();
  } catch {
    throw new UnreadableFileError(file.name);
  }
}

export async function uploadFile(file: File, { uploadId, signal, onUploadId, onProgress, retries = MAX_RETRIES }: UploadOptions): Promise<string> {
  await ensureReadable(file);
  let status = uploadId ? await getUpload(uploadId, signal) : null;
  if (!status) {
    status = await startUpload(file, signal);
    rememberUpload(file, status.id);
  }
  const id = status.id;
  onUploadId?.(id);
  let offset = status.offset;
  onProgress?.(offset);
  let failures = 0;
  while (offset < file.size) {
    if (signal.aborted) throw abortError();
    const chunk = file.slice(offset, Math.min(file.size, offset + CHUNK_SIZE));
    const base = offset;
    try {
      const result = await putChunk(id, base, chunk, (sent) => onProgress?.(base + sent), signal);
      offset = result.offset;
      failures = 0;
      onProgress?.(offset);
    } catch (err) {
      if (isAbortError(err)) throw err;
      if (err instanceof UploadHttpError && err.status === 409 && err.offset !== undefined) {
        // The server has a different byte count (e.g. a reply got lost): continue from its offset.
        offset = err.offset;
        onProgress?.(offset);
        if (++failures > MAX_RETRIES) throw err;
        continue;
      }
      if (!retryable(err) || ++failures > retries) throw err;
      // A failed send can also mean the file itself became unreadable; that never recovers.
      if (!(err instanceof UploadHttpError)) await ensureReadable(file);
      await sleep(Math.min(16_000, 1000 * 2 ** (failures - 1)), signal);
      try {
        const current = await getUpload(id, signal);
        if (!current) throw new UploadHttpError('上传已过期，请重新发送', 404);
        offset = current.offset;
        onProgress?.(offset);
      } catch (statusErr) {
        if (statusErr instanceof UploadHttpError && statusErr.status === 404) throw statusErr;
        // still offline: keep the offset; the next PUT corrects it via 409 if needed
      }
    }
  }
  return id;
}

// sendErrorText explains why sending failed, and whether pressing the button again can help
// (a dropped connection or an expired upload can; a refused file or request cannot).
export function sendErrorText(err: unknown): { text: string; retry: boolean } {
  if (err instanceof UnreadableFileError) return { text: `${err.message}，请移除它`, retry: false };
  if (!(err instanceof UploadHttpError)) {
    return { text: err instanceof Error ? err.message : '发送失败', retry: true };
  }
  const raw = err.message;
  if (raw.startsWith('too many unfinished uploads')) {
    return { text: '服务器上还有太多没传完的文件，请移除一些后再试（中断超过 10 分钟的会自动让出位置）', retry: false };
  }
  if (raw.startsWith('too many files')) return { text: `一条最多带 ${MAX_ITEM_FILES} 个文件，请移除一些后再发送`, retry: false };
  if (raw.startsWith('file exceeds')) return { text: '有文件超过 2GB，请移除后再发送', retry: false };
  if (err.status === 404) return { text: '上传已过期，再点一次会重新上传', retry: true };
  if (err.status >= 500 || err.status === 408) return { text: `${raw}，可以再试一次`, retry: true };
  return { text: raw, retry: false };
}
