import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  changeOwnPassword,
  createItemFromUploads,
  deleteItem,
  updateItemVisibility,
  deleteUser,
  getSession,
  listItems,
  listUsers,
  login,
  logout,
  saveAttachmentToDrive,
  saveUser,
  type Attachment,
  type Item,
  type UserRecord,
} from './api';
import ApiTokensPanel from './ApiTokensPanel';
import AppearancePanel from './AppearancePanel';
import { backupUnfinished, setBackupUser } from './backup';
import { BackupBadge } from './BackupPanel';
import DrivePanel from './DrivePanel';
import { pickedFromDrop } from './dropFiles';
import AttachmentViewer, { fileExtension } from './AttachmentViewer';
import { attachmentKind, copyAttachment, copyKind, shareAttachment, shareLabel } from './fileActions';
import { formatSize, formatTime } from './format';
import { autoReload, mayAutoReload, newerBuildAvailable, notePickerOpened } from './version';
import { MAX_ITEM_FILES, PHOTO_ACCEPT, discardUpload, findResumableUpload, forgetUpload, isAbortError, sendErrorText, uploadFile } from './uploader';

type PendingFile = {
  id: string;
  file: File;
  previewUrl?: string;
  // Resumable upload state: bytes the server has, and the server-side upload id.
  uploadId?: string;
  loaded: number;
  uploading: boolean;
};

type Tab = 'shared' | 'private';
type View = 'clipboard' | 'drive';

const VIEW_KEY = 'shared-clipboard:view';

function savedView(): View {
  try {
    return localStorage.getItem(VIEW_KEY) === 'drive' ? 'drive' : 'clipboard';
  } catch {
    return 'clipboard';
  }
}

const COLLAPSE_CHARS = 280;
// An item with more files than this shows the first few, so its actions stay within reach.
const COLLAPSED_ATTACHMENTS = 6;

function App() {
  const [sessionChecked, setSessionChecked] = useState(false);
  const [authenticated, setAuthenticated] = useState(false);
  const [currentUser, setCurrentUser] = useState('');
  const [isAdmin, setIsAdmin] = useState(false);
  const [bootstrapAdminUsername, setBootstrapAdminUsername] = useState('');
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [items, setItems] = useState<Item[]>([]);
  const [users, setUsers] = useState<UserRecord[]>([]);
  const [newUsername, setNewUsername] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [newIsAdmin, setNewIsAdmin] = useState(false);
  const [currentPassword, setCurrentPassword] = useState('');
  const [nextPassword, setNextPassword] = useState('');
  const [message, setMessage] = useState('');
  const [itemVisibility, setItemVisibility] = useState<'shared' | 'private'>('private');
  const [pendingFiles, setPendingFiles] = useState<PendingFile[]>([]);
  // Why the last send failed when pressing the button again cannot help (cleared when the files change).
  const [sendBlocked, setSendBlocked] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [toast, setToast] = useState<string | null>(null);
  const [tab, setTab] = useState<Tab>('private');
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  const [allFiles, setAllFiles] = useState<Record<string, boolean>>({});
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [viewing, setViewing] = useState<Attachment | null>(null);
  const [fileBusy, setFileBusy] = useState<Record<string, boolean>>({});
  const [live, setLive] = useState(false);
  const [uploading, setUploading] = useState(false);
  const [view, setView] = useState<View>(savedView);
  const [driveReload, setDriveReload] = useState(0);
  const [updateReady, setUpdateReady] = useState(false);
  const safeToReloadRef = useRef(false);
  const uploadAbortRef = useRef<AbortController | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const photoInputRef = useRef<HTMLInputElement | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const pendingFilesRef = useRef<PendingFile[]>([]);
  const toastTimer = useRef<number | undefined>(undefined);

  const showToast = useCallback((text: string) => {
    setToast(text);
    window.clearTimeout(toastTimer.current);
    toastTimer.current = window.setTimeout(() => setToast(null), 2000);
  }, []);

  useEffect(() => {
    void bootstrap();
  }, []);

  useEffect(() => {
    pendingFilesRef.current = pendingFiles;
  }, [pendingFiles]);

  useEffect(() => {
    return () => {
      pendingFilesRef.current.forEach((file) => file.previewUrl && URL.revokeObjectURL(file.previewUrl));
    };
  }, []);

  // Reloading for a new release must not throw away a draft, an upload or an open file.
  safeToReloadRef.current = view === 'clipboard' && !busy && !message.trim() && pendingFiles.length === 0 && !viewing && !settingsOpen;

  useEffect(() => {
    setBackupUser(authenticated ? currentUser : '');
  }, [authenticated, currentUser]);

  // Home-screen web apps have no pull-to-refresh and are often resumed from the background:
  // reload the list whenever the app comes back to the foreground, and pick up a new release.
  useEffect(() => {
    if (!authenticated) return;
    const onVisible = () => {
      if (document.visibilityState !== 'visible') return;
      void refreshItems(true);
      void newerBuildAvailable().then((newer) => {
        if (!newer || backupUnfinished()) return;
        if (safeToReloadRef.current && mayAutoReload()) autoReload();
        else setUpdateReady(true);
      });
    };
    document.addEventListener('visibilitychange', onVisible);
    window.addEventListener('pageshow', onVisible);
    return () => {
      document.removeEventListener('visibilitychange', onVisible);
      window.removeEventListener('pageshow', onVisible);
    };
  }, [authenticated]);

  // Live updates: the server pushes a notice whenever an item visible to us is added or removed,
  // and we reload the list. EventSource reconnects by itself; on (re)connect we resync.
  useEffect(() => {
    if (!authenticated || typeof EventSource === 'undefined') return;
    const source = new EventSource('/api/events');
    let timer: number | undefined;
    const reload = () => {
      window.clearTimeout(timer);
      timer = window.setTimeout(() => void refreshItems(true), 150);
    };
    source.onopen = () => {
      setLive(true);
      reload();
    };
    source.onerror = () => setLive(false);
    source.addEventListener('item', reload);
    // A photo backup announces every file it stores, so events that come thick and fast share a reload.
    let driveTimer: number | undefined;
    let driveReloadedAt = 0;
    source.addEventListener('drive', () => {
      driveTimer ??= window.setTimeout(() => {
        driveTimer = undefined;
        driveReloadedAt = Date.now();
        setDriveReload((n) => n + 1);
      }, Math.max(0, driveReloadedAt + 5000 - Date.now()));
    });
    return () => {
      window.clearTimeout(timer);
      window.clearTimeout(driveTimer);
      source.close();
      setLive(false);
    };
  }, [authenticated]);

  // Grow the textarea with its content instead of scrolling inside a tiny box.
  useEffect(() => {
    const el = textareaRef.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.45)}px`;
  }, [message]);

  function resetSession() {
    setAuthenticated(false);
    setCurrentUser('');
    setIsAdmin(false);
    setBootstrapAdminUsername('');
    setItems([]);
    setUsers([]);
    setSettingsOpen(false);
    setViewing(null);
  }

  async function bootstrap() {
    try {
      const session = await getSession();
      setAuthenticated(session.authenticated);
      setCurrentUser(session.username ?? '');
      setIsAdmin(Boolean(session.isAdmin));
      setBootstrapAdminUsername(session.bootstrapAdminUsername ?? '');
      if (session.authenticated) {
        await refreshItems();
        if (session.isAdmin) await refreshUsers();
      }
    } catch {
      resetSession();
    } finally {
      setSessionChecked(true);
    }
  }

  async function refreshItems(silent = false) {
    if (!silent) setRefreshing(true);
    try {
      setItems(await listItems());
    } catch (err) {
      if (err instanceof Error && /authentication required/.test(err.message)) {
        resetSession();
        setError('登录已过期，请重新登录');
      } else if (!silent) {
        showToast(err instanceof Error ? err.message : '刷新失败');
      }
    } finally {
      if (!silent) setRefreshing(false);
    }
  }

  async function refreshUsers() {
    setUsers(await listUsers());
  }

  async function onLogin(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError(null);
    setBusy(true);
    try {
      await login(username.trim(), password);
      const session = await getSession();
      setPassword('');
      setAuthenticated(true);
      setCurrentUser(session.username ?? username);
      setIsAdmin(Boolean(session.isAdmin));
      setBootstrapAdminUsername(session.bootstrapAdminUsername ?? '');
      await refreshItems();
      if (session.isAdmin) await refreshUsers();
      else setUsers([]);
    } catch (err) {
      setError(err instanceof Error ? err.message : '登录失败');
    } finally {
      setBusy(false);
      setSessionChecked(true);
    }
  }

  async function onLogout() {
    setBusy(true);
    setError(null);
    try {
      await logout();
      resetSession();
    } catch (err) {
      showToast(err instanceof Error ? err.message : '退出失败');
    } finally {
      setBusy(false);
    }
  }

  function addFiles(files: FileList | File[]) {
    let incoming = Array.from(files);
    if (incoming.length === 0) return;
    const room = MAX_ITEM_FILES - pendingFilesRef.current.length;
    if (incoming.length > room) {
      showToast(room > 0 ? `一条最多带 ${MAX_ITEM_FILES} 个文件，多出的 ${incoming.length - room} 个没有加入` : `一条最多带 ${MAX_ITEM_FILES} 个文件，请先发送`);
      incoming = incoming.slice(0, Math.max(0, room));
      if (incoming.length === 0) return;
    }
    setSendBlocked(null);
    const mapped: PendingFile[] = incoming.map((file) => ({
      id: `${file.name}-${file.size}-${crypto.randomUUID()}`,
      file,
      previewUrl: file.type.startsWith('image/') ? URL.createObjectURL(file) : undefined,
      loaded: 0,
      uploading: false,
    }));
    setPendingFiles((current) => [...current, ...mapped]);
    // A file re-selected after an interrupted upload (even across reloads) continues where it stopped.
    mapped.forEach((entry) => {
      void findResumableUpload(entry.file).then((status) => {
        if (status) patchPendingFile(entry.id, { uploadId: status.id, loaded: status.offset });
      });
    });
  }

  function patchPendingFile(id: string, patch: Partial<PendingFile>) {
    setPendingFiles((current) => current.map((entry) => (entry.id === id ? { ...entry, ...patch } : entry)));
  }

  function removePendingFile(id: string) {
    setSendBlocked(null);
    const target = pendingFiles.find((entry) => entry.id === id);
    if (target) void discardUpload(target.file, target.uploadId);
    setPendingFiles((current) => {
      const removed = current.find((entry) => entry.id === id);
      if (removed?.previewUrl) URL.revokeObjectURL(removed.previewUrl);
      return current.filter((entry) => entry.id !== id);
    });
  }

  function openPicker(input: React.RefObject<HTMLInputElement | null>) {
    notePickerOpened();
    input.current?.click();
  }

  function removeAllPendingFiles() {
    setSendBlocked(null);
    pendingFiles.forEach((entry) => {
      void discardUpload(entry.file, entry.uploadId);
      if (entry.previewUrl) URL.revokeObjectURL(entry.previewUrl);
    });
    setPendingFiles([]);
  }

  // "粘贴" button: on iPhone there is no Ctrl+V, and long-press → paste into a textarea
  // cannot paste images. The async Clipboard API covers both (iOS shows a "Paste" bubble).
  async function pasteFromClipboard() {
    try {
      if (navigator.clipboard?.read) {
        const clipboardItems = await navigator.clipboard.read();
        const files: File[] = [];
        let pastedText = '';
        for (const clipboardItem of clipboardItems) {
          const imageType = clipboardItem.types.find((type) => type.startsWith('image/'));
          if (imageType) {
            const blob = await clipboardItem.getType(imageType);
            const ext = imageType.split('/')[1] || 'png';
            files.push(new File([blob], `粘贴图片-${Date.now()}.${ext}`, { type: imageType }));
          } else if (clipboardItem.types.includes('text/plain')) {
            pastedText += await (await clipboardItem.getType('text/plain')).text();
          }
        }
        if (files.length) addFiles(files);
        if (pastedText) setMessage((current) => (current ? `${current}\n${pastedText}` : pastedText));
        if (!files.length && !pastedText) showToast('剪贴板为空');
        return;
      }
      const pastedText = await navigator.clipboard.readText();
      if (pastedText) setMessage((current) => (current ? `${current}\n${pastedText}` : pastedText));
      else showToast('剪贴板为空');
    } catch {
      showToast('无法读取剪贴板，请长按输入框粘贴');
    }
  }

  async function submitItem(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!message.trim() && pendingFiles.length === 0) {
      showToast('请输入消息或添加附件');
      return;
    }
    setBusy(true);
    setSendBlocked(null);
    const controller = new AbortController();
    uploadAbortRef.current = controller;
    const files = pendingFiles;
    try {
      const uploadIds: string[] = [];
      if (files.length > 0) setUploading(true);
      for (const entry of files) {
        patchPendingFile(entry.id, { uploading: true });
        try {
          const uploadId = await uploadFile(entry.file, {
            uploadId: entry.uploadId,
            signal: controller.signal,
            onUploadId: (id) => patchPendingFile(entry.id, { uploadId: id }),
            onProgress: (loaded) => patchPendingFile(entry.id, { loaded }),
          });
          uploadIds.push(uploadId);
        } finally {
          patchPendingFile(entry.id, { uploading: false });
        }
      }
      setUploading(false);
      const created = await createItemFromUploads(message, uploadIds, itemVisibility);
      setItems((current) => (current.some((item) => item.id === created.id) ? current : [created, ...current]));
      setMessage('');
      setTab(created.visibility === 'private' ? 'private' : 'shared');
      files.forEach((entry) => {
        forgetUpload(entry.file);
        if (entry.previewUrl) URL.revokeObjectURL(entry.previewUrl);
      });
      setPendingFiles([]);
      textareaRef.current?.blur();
      showToast('已发送');
    } catch (err) {
      if (isAbortError(err)) {
        showToast('已暂停，点“继续上传”从断点继续');
      } else {
        const { text, retry } = sendErrorText(err);
        if (!retry) setSendBlocked(text);
        showToast(retry && files.length > 0 ? `${text}，可点“继续上传”从断点继续` : text);
      }
    } finally {
      uploadAbortRef.current = null;
      setUploading(false);
      setBusy(false);
    }
  }

  function pauseUpload() {
    uploadAbortRef.current?.abort();
  }

  function switchView(next: View) {
    setView(next);
    try {
      localStorage.setItem(VIEW_KEY, next);
    } catch {
      // only a convenience
    }
  }

  async function saveToDrive(itemId: string, attachment: Attachment) {
    const key = `drive:${attachment.url}`;
    setFileBusy((current) => ({ ...current, [key]: true }));
    try {
      await saveAttachmentToDrive(itemId, attachment.storedName);
      setDriveReload((n) => n + 1);
      showToast('已存到“我的网盘”');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '保存失败');
    } finally {
      setFileBusy((current) => ({ ...current, [key]: false }));
    }
  }

  async function saveUserAccount(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!newUsername.trim() || !newPassword.trim()) {
      showToast('请输入用户名和密码');
      return;
    }
    setBusy(true);
    try {
      await saveUser(newUsername.trim(), newPassword, newIsAdmin);
      setNewUsername('');
      setNewPassword('');
      setNewIsAdmin(false);
      await refreshUsers();
      showToast('用户已保存');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '保存用户失败');
    } finally {
      setBusy(false);
    }
  }

  async function submitPasswordChange(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!currentPassword.trim() || !nextPassword.trim()) {
      showToast('请输入当前密码和新密码');
      return;
    }
    setBusy(true);
    try {
      await changeOwnPassword(currentPassword, nextPassword);
      setCurrentPassword('');
      setNextPassword('');
      resetSession();
      setError('密码修改成功，请使用新密码重新登录');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '修改密码失败');
    } finally {
      setBusy(false);
    }
  }

  async function removeManagedUser(name: string) {
    if (!window.confirm(`删除用户 ${name} 后，该账号及其会话将立即失效，确认删除？`)) return;
    setBusy(true);
    try {
      await deleteUser(name);
      setUsers((current) => current.filter((user) => user.username !== name));
    } catch (err) {
      showToast(err instanceof Error ? err.message : '删除用户失败');
    } finally {
      setBusy(false);
    }
  }

  async function removeItem(id: string) {
    if (!window.confirm('删除后服务器也不会保留备份，确认删除？')) return;
    setBusy(true);
    try {
      await deleteItem(id);
      setItems((current) => current.filter((item) => item.id !== id));
    } catch (err) {
      showToast(err instanceof Error ? err.message : '删除失败');
    } finally {
      setBusy(false);
    }
  }

  async function toggleVisibility(item: Item) {
    const next = item.visibility === 'shared' ? 'private' : 'shared';
    setBusy(true);
    try {
      const updated = await updateItemVisibility(item.id, next);
      setItems((current) => current.map((entry) => (entry.id === updated.id ? { ...entry, visibility: updated.visibility } : entry)));
      showToast(next === 'shared' ? '已改为共享' : '已改为仅自己可见');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '修改可见范围失败');
    } finally {
      setBusy(false);
    }
  }

  async function copyMessage(item: Item) {
    try {
      await navigator.clipboard.writeText(item.message);
      showToast('已复制');
    } catch {
      // Fallback for browsers/contexts without the async Clipboard API.
      const area = document.createElement('textarea');
      area.value = item.message;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.appendChild(area);
      area.select();
      area.setSelectionRange(0, area.value.length);
      const ok = document.execCommand('copy');
      area.remove();
      showToast(ok ? '已复制' : '复制失败，请长按文本手动复制');
    }
  }

  async function copyFile(attachment: Attachment) {
    try {
      await copyAttachment(attachment);
      showToast(copyKind(attachment) === 'image' ? '图片已复制，可粘贴到其他 App' : '文件内容已复制');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '复制失败');
    }
  }

  async function shareFile(attachment: Attachment) {
    setFileBusy((cur) => ({ ...cur, [attachment.url]: true }));
    try {
      if ((await shareAttachment(attachment)) === 'retry') showToast('文件已就绪，请再点一次“分享”');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '分享失败');
    } finally {
      setFileBusy((cur) => ({ ...cur, [attachment.url]: false }));
    }
  }

  const totalBytes = pendingFiles.reduce((sum, entry) => sum + entry.file.size, 0);
  const uploadedBytes = pendingFiles.reduce((sum, entry) => sum + Math.min(entry.loaded, entry.file.size), 0);
  const totalPercent = totalBytes > 0 ? Math.floor((uploadedBytes / totalBytes) * 100) : 0;
  const canResume = pendingFiles.some((entry) => entry.loaded > 0);
  const sharedItems = useMemo(() => items.filter((item) => item.visibility === 'shared'), [items]);
  const privateItems = useMemo(() => items.filter((item) => item.visibility === 'private'), [items]);
  const visibleItems = tab === 'shared' ? sharedItems : privateItems;
  const closeViewer = useCallback(() => setViewing(null), []);

  if (!sessionChecked) {
    return <div className="center-panel">正在检查登录状态…</div>;
  }

  if (!authenticated) {
    return (
      <div className="login-page">
        <div className="card login-card">
          <h1>共享剪贴板</h1>
          <p className="hint">在多台设备之间共享文字、图片和文件。</p>
          <form onSubmit={onLogin} className="stack gap-16">
            <label>
              <span>用户名</span>
              <input
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                autoComplete="username"
                autoCapitalize="none"
                autoCorrect="off"
                spellCheck={false}
                required
              />
            </label>
            <label>
              <span>密码</span>
              <input value={password} onChange={(e) => setPassword(e.target.value)} type="password" autoComplete="current-password" required />
            </label>
            {error && <div className="error">{error}</div>}
            <button type="submit" className="block" disabled={busy}>{busy ? '登录中…' : '登录'}</button>
          </form>
        </div>
      </div>
    );
  }

  function renderAttachment(itemId: string, attachment: Attachment) {
    const kind = attachmentKind(attachment);
    const copyable = copyKind(attachment);
    const sharing = fileBusy[attachment.url];
    return (
      <div key={attachment.storedName} className="attachment-entry">
        <button type="button" className="attachment-tile" onClick={() => setViewing(attachment)}>
          {attachment.previewUrl ? (
            <img src={attachment.previewUrl} alt={attachment.name} loading="lazy" />
          ) : (
            <div className={`file-icon kind-${kind}`}>{kind === 'video' ? '▶' : fileExtension(attachment.name)}</div>
          )}
          <span className="attachment-name">{attachment.name}</span>
          <span className="attachment-size">{formatSize(attachment.size)}</span>
        </button>
        <div className="attachment-actions">
          {copyable && (
            <button type="button" className="secondary" onClick={() => void copyFile(attachment)}>
              复制
            </button>
          )}
          <button type="button" className="secondary" onClick={() => void shareFile(attachment)} disabled={sharing}>
            {sharing ? '准备中…' : shareLabel}
          </button>
          <button type="button" className="secondary" onClick={() => void saveToDrive(itemId, attachment)} disabled={fileBusy[`drive:${attachment.url}`]} title="存到我的网盘">
            存网盘
          </button>
        </div>
      </div>
    );
  }

  function renderItem(item: Item) {
    const long = item.message.length > COLLAPSE_CHARS || item.message.split('\n').length > 8;
    const isExpanded = expanded[item.id];
    const mine = item.createdBy === currentUser;
    const fileCount = item.attachments.length;
    const foldFiles = fileCount > COLLAPSED_ATTACHMENTS && !allFiles[item.id];
    const shownFiles = foldFiles ? item.attachments.slice(0, COLLAPSED_ATTACHMENTS) : item.attachments;
    return (
      <article key={item.id} className={`item-card ${item.visibility === 'private' ? 'private-item-card' : ''}`}>
        <div className="item-meta">
          <span>{mine ? '我' : item.createdBy || '未知用户'}</span>
          <span>·</span>
          <time dateTime={item.createdAt}>{formatTime(item.createdAt)}</time>
          {fileCount > 1 && (
            <>
              <span>·</span>
              <span>{fileCount} 个文件</span>
            </>
          )}
          {item.source === 'api' && (
            <span className="source-badge" title="通过 API 令牌上传">
              来自 {item.sourceName || 'API'}
            </span>
          )}
        </div>
        {item.message && (
          <>
            <pre className={`message-block ${long && !isExpanded ? 'collapsed' : ''}`}>{item.message}</pre>
            {long && (
              <button type="button" className="link-button" onClick={() => setExpanded((cur) => ({ ...cur, [item.id]: !isExpanded }))}>
                {isExpanded ? '收起' : '展开全文'}
              </button>
            )}
          </>
        )}
        {fileCount > 0 && <div className="attachment-grid">{shownFiles.map((attachment) => renderAttachment(item.id, attachment))}</div>}
        {fileCount > COLLAPSED_ATTACHMENTS && (
          <button type="button" className="secondary block" onClick={() => setAllFiles((cur) => ({ ...cur, [item.id]: !cur[item.id] }))}>
            {foldFiles ? `显示全部 ${fileCount} 个文件（还有 ${fileCount - COLLAPSED_ATTACHMENTS} 个）` : `收起，只显示前 ${COLLAPSED_ATTACHMENTS} 个`}
          </button>
        )}
        <div className="item-actions">
          {item.message && (
            <button type="button" className="secondary" onClick={() => void copyMessage(item)}>
              复制文本
            </button>
          )}
          {mine && (
            <button
              type="button"
              className="ghost"
              onClick={() => void toggleVisibility(item)}
              disabled={busy}
              title={item.visibility === 'shared' ? '改为仅自己可见' : '共享给所有人'}
            >
              {item.visibility === 'shared' ? '设为仅自己' : '设为共享'}
            </button>
          )}
          <button type="button" className="danger ghost" onClick={() => void removeItem(item.id)} disabled={busy}>
            删除
          </button>
        </div>
      </article>
    );
  }

  return (
    <div className="page">
      <header className="topbar">
        <div className="topbar-title">
          <h1>共享剪贴板</h1>
          <span className="hint">
            <span className={`live-dot ${live ? 'on' : ''}`} title={live ? '实时同步已连接' : '实时同步未连接'} />
            {currentUser}{isAdmin ? ' · 管理员' : ''}
          </span>
        </div>
        <div className="topbar-actions">
          <button
            type="button"
            className="secondary icon-button"
            onClick={() => (view === 'drive' ? setDriveReload((n) => n + 1) : void refreshItems())}
            disabled={refreshing}
            aria-label="刷新"
          >
            <span className={refreshing ? 'spin' : ''}>↻</span>
          </button>
          <button type="button" className="secondary icon-button" onClick={() => setSettingsOpen(true)} aria-label="设置">
            ⚙
          </button>
        </div>
      </header>

      <nav className="segmented view-switch" aria-label="功能">
        <button type="button" className={view === 'clipboard' ? 'active' : ''} aria-current={view === 'clipboard' ? 'page' : undefined} onClick={() => switchView('clipboard')}>
          剪贴板
        </button>
        <button type="button" className={view === 'drive' ? 'active' : ''} aria-current={view === 'drive' ? 'page' : undefined} onClick={() => switchView('drive')}>
          网盘 <BackupBadge />
        </button>
      </nav>

      {view === 'drive' ? (
        <main className="drive-layout">
          <DrivePanel currentUser={currentUser} reloadKey={driveReload} onToast={showToast} onOpenFile={setViewing} />
        </main>
      ) : (
      <main className="layout">
        <section className="card composer-card">
          <form onSubmit={submitItem} className="stack gap-12">
            <textarea
              ref={textareaRef}
              value={message}
              onChange={(e) => setMessage(e.target.value)}
              rows={3}
              placeholder="输入或粘贴文字…"
              onPaste={(event) => {
                const files = Array.from(event.clipboardData.files);
                if (files.length > 0) addFiles(files);
              }}
            />
            <div
              className="composer-tools"
              onDragOver={(event) => {
                event.preventDefault();
                event.dataTransfer.dropEffect = 'copy';
              }}
              onDrop={(event) => {
                event.preventDefault();
                // A dropped folder contributes the files inside it (a clipboard item has no folders).
                void pickedFromDrop(event.dataTransfer)
                  .then((picked) => {
                    if (picked.folders > 0) {
                      showToast(picked.files.length > 0 ? `已加入文件夹中的 ${picked.files.length} 个文件` : '文件夹是空的');
                    }
                    addFiles(picked.files.map((entry) => entry.file));
                  })
                  .catch(() => showToast('无法读取拖入的内容'));
              }}
            >
              <button type="button" className="secondary" onClick={() => void pasteFromClipboard()}>粘贴</button>
              <button type="button" className="secondary" onClick={() => openPicker(photoInputRef)}>照片</button>
              <button type="button" className="secondary" onClick={() => openPicker(fileInputRef)}>文件</button>
              <input
                ref={photoInputRef}
                type="file"
                accept={PHOTO_ACCEPT}
                multiple
                hidden
                onChange={(event) => {
                  if (event.target.files) {
                    addFiles(event.target.files);
                    event.target.value = '';
                  }
                }}
              />
              <input
                ref={fileInputRef}
                type="file"
                multiple
                hidden
                onChange={(event) => {
                  if (event.target.files) {
                    addFiles(event.target.files);
                    event.target.value = '';
                  }
                }}
              />
              <span className="hint drop-hint">也可拖拽文件到这里</span>
            </div>
            {pendingFiles.length > 0 && (
              <div className="pending-head">
                <span>
                  已选 {pendingFiles.length} 个文件 · {formatSize(totalBytes)}
                </span>
                <button type="button" className="link-button" onClick={removeAllPendingFiles} disabled={busy}>
                  全部移除
                </button>
              </div>
            )}
            {pendingFiles.length > 0 && (
              <div className="pending-strip">
                {pendingFiles.map((entry) => {
                  const percent = entry.file.size > 0 ? Math.floor((entry.loaded / entry.file.size) * 100) : entry.loaded > 0 ? 100 : 0;
                  const started = entry.loaded > 0 || entry.uploading;
                  return (
                    <div key={entry.id} className="pending-item">
                      <div className="pending-thumb">
                        {entry.previewUrl ? <img src={entry.previewUrl} alt={entry.file.name} /> : <div className="file-icon">{fileExtension(entry.file.name)}</div>}
                        {started && (
                          <div className={`pending-progress${percent >= 100 ? ' done' : ''}`}>
                            <div className="progress-track"><div className="progress-fill" style={{ width: `${percent}%` }} /></div>
                            <span>{percent >= 100 ? '已上传' : `${percent}%`}</span>
                          </div>
                        )}
                      </div>
                      <span className="attachment-name">{entry.file.name}</span>
                      <span className="attachment-size">
                        {started && percent < 100 ? `${formatSize(entry.loaded)} / ${formatSize(entry.file.size)}` : formatSize(entry.file.size)}
                      </span>
                      <button type="button" className="remove-badge" onClick={() => removePendingFile(entry.id)} disabled={busy} aria-label={`移除 ${entry.file.name}`}>×</button>
                    </div>
                  );
                })}
              </div>
            )}
            {pendingFiles.length > 0 && (uploading || busy || uploadedBytes > 0 || sendBlocked) && (
              <div className="upload-summary" role="status" aria-live="polite">
                <div className="upload-summary-text">
                  <span>
                    {uploading
                      ? `上传中 ${formatSize(uploadedBytes)} / ${formatSize(totalBytes)}`
                      : busy
                        ? '上传完成，正在发送…（照片多时要等一会）'
                        : uploadedBytes < totalBytes
                          ? `${sendBlocked ? '未发送' : '已暂停，可续传'} ${formatSize(uploadedBytes)} / ${formatSize(totalBytes)}`
                          : `已上传 ${formatSize(uploadedBytes)}`}
                  </span>
                  <span>{totalPercent}%</span>
                </div>
                <div className="progress-track" role="progressbar" aria-valuemin={0} aria-valuemax={100} aria-valuenow={totalPercent}>
                  <div className="progress-fill" style={{ width: `${totalPercent}%` }} />
                </div>
                {uploading && (
                  <button type="button" className="secondary" onClick={pauseUpload}>暂停</button>
                )}
                {sendBlocked && !busy && <p className="upload-error">{sendBlocked}</p>}
              </div>
            )}
            <div className="composer-footer">
              <div className="segmented" role="group" aria-label="可见范围">
                <button type="button" className={itemVisibility === 'private' ? 'active' : ''} onClick={() => setItemVisibility('private')}>
                  仅自己
                </button>
                <button type="button" className={itemVisibility === 'shared' ? 'active' : ''} onClick={() => setItemVisibility('shared')}>
                  所有人
                </button>
              </div>
              <button type="submit" className="send-button" disabled={busy || sendBlocked !== null}>
                {busy ? (uploading ? `上传中 ${totalPercent}%` : '发送中…') : sendBlocked ? '无法发送' : canResume ? '继续上传' : '发送'}
              </button>
            </div>
          </form>
        </section>

        <section className="list-section">
          <div className="segmented tabs" role="tablist">
            <button type="button" role="tab" aria-selected={tab === 'private'} className={tab === 'private' ? 'active' : ''} onClick={() => setTab('private')}>
              {isAdmin ? '用户独享' : '仅自己'} <span className="count">{privateItems.length}</span>
            </button>
            <button type="button" role="tab" aria-selected={tab === 'shared'} className={tab === 'shared' ? 'active' : ''} onClick={() => setTab('shared')}>
              所有人可见 <span className="count">{sharedItems.length}</span>
            </button>
          </div>
          {visibleItems.length === 0 ? (
            <div className="empty">{tab === 'shared' ? '暂无共享内容' : '暂无独享内容'}</div>
          ) : (
            <div className="item-list">{visibleItems.map(renderItem)}</div>
          )}
        </section>
      </main>
      )}

      {settingsOpen && (
        <div className="sheet-backdrop" onClick={() => setSettingsOpen(false)}>
          <div className="sheet" role="dialog" aria-modal="true" aria-label="设置" onClick={(e) => e.stopPropagation()}>
            <div className="sheet-header">
              <h2>设置</h2>
              <button type="button" className="secondary" onClick={() => setSettingsOpen(false)}>完成</button>
            </div>

            <AppearancePanel />

            <section className="sheet-section">
              <h3>修改我的密码</h3>
              <form className="stack gap-12" onSubmit={submitPasswordChange}>
                <input value={currentPassword} onChange={(e) => setCurrentPassword(e.target.value)} type="password" autoComplete="current-password" placeholder="当前密码" />
                <input value={nextPassword} onChange={(e) => setNextPassword(e.target.value)} type="password" autoComplete="new-password" placeholder="新密码" />
                <button type="submit" className="secondary block" disabled={busy}>修改密码</button>
              </form>
            </section>

            <ApiTokensPanel onToast={showToast} />

            {isAdmin && (
              <section className="sheet-section">
                <h3>用户管理</h3>
                <form onSubmit={saveUserAccount} className="stack gap-12">
                  <input
                    value={newUsername}
                    onChange={(e) => setNewUsername(e.target.value)}
                    placeholder="新增 / 重置的用户名"
                    autoCapitalize="none"
                    autoCorrect="off"
                    spellCheck={false}
                  />
                  <input value={newPassword} onChange={(e) => setNewPassword(e.target.value)} type="password" autoComplete="new-password" placeholder="设置密码" />
                  <label className="checkbox-row">
                    <input type="checkbox" checked={newIsAdmin} onChange={(e) => setNewIsAdmin(e.target.checked)} />
                    <span>设为管理员</span>
                  </label>
                  <button type="submit" className="block" disabled={busy}>{busy ? '保存中…' : '保存用户'}</button>
                </form>
                <div className="user-list">
                  {users.map((user) => (
                    <div key={user.username} className="user-row">
                      <div className="managed-user-meta">
                        <strong>{user.username}</strong>
                        <span>{user.isAdmin ? '管理员' : '普通用户'} · {formatTime(user.updatedAt)}</span>
                      </div>
                      <button
                        type="button"
                        className="danger ghost"
                        onClick={() => void removeManagedUser(user.username)}
                        disabled={busy || user.username === currentUser || user.username === bootstrapAdminUsername}
                      >
                        删除
                      </button>
                    </div>
                  ))}
                </div>
              </section>
            )}

            <section className="sheet-section">
              <button type="button" className="danger block" onClick={() => void onLogout()} disabled={busy}>退出登录</button>
              <p className="hint">删除内容即从服务器移除，不保留历史备份。</p>
            </section>
          </div>
        </div>
      )}

      {viewing && <AttachmentViewer attachment={viewing} onClose={closeViewer} onToast={showToast} />}
      {updateReady && (
        <div className="update-banner" role="status">
          <span>有新版本可用</span>
          <button type="button" onClick={() => window.location.reload()}>立即刷新</button>
          <button type="button" className="ghost" onClick={() => setUpdateReady(false)} aria-label="稍后">稍后</button>
        </div>
      )}
      {toast && <div className="toast" role="status">{toast}</div>}
    </div>
  );
}

export default App;
