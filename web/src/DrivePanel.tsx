import { useCallback, useEffect, useRef, useState } from 'react';
import {
  addDriveFile,
  createDriveFolder,
  deleteDriveNode,
  driveZipUrl,
  emptyDriveTrash,
  ensureDriveFolder,
  listDrive,
  restoreDriveNode,
  searchDrive,
  updateDriveNode,
  type Attachment,
  type DriveListing,
  type DriveNode,
  type DriveScope,
} from './api';
import { fileExtension } from './AttachmentViewer';
import DriveLinks from './DriveLinks';
import { pickedFromDrop, pickedFromFolderInput, supportsFolderPicker, type Picked, type PickedFile } from './dropFiles';
import { attachmentKind, isIOS } from './fileActions';
import { folderSummary, formatSize, formatTime } from './format';
import { PHOTO_ACCEPT, discardUpload, findResumableUpload, forgetUpload, isAbortError, sendErrorText, uploadFile } from './uploader';
import { notePickerOpened } from './version';

type UploadTask = {
  id: string;
  file: File;
  parentId: string;
  // Subfolder path below parentId for files from an uploaded folder ("" otherwise).
  dir: string;
  uploadId?: string;
  loaded: number;
  state: 'queued' | 'uploading' | 'paused' | 'error';
  error?: string;
};

type Props = {
  currentUser: string;
  reloadKey: number;
  onToast: (message: string) => void;
  onOpenFile: (attachment: Attachment) => void;
};

function FolderIcon() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true">
      <path d="M3 7.5A2.5 2.5 0 0 1 5.5 5h3.6c.6 0 1.2.25 1.6.7l1.1 1.1c.2.2.45.3.7.3h6A2.5 2.5 0 0 1 21 9.6v7.9a2.5 2.5 0 0 1-2.5 2.5h-13A2.5 2.5 0 0 1 3 17.5z" fill="currentColor" opacity="0.9" />
      <path d="M3 10h18" stroke="var(--surface)" strokeWidth="1.2" opacity="0.5" />
    </svg>
  );
}

const emptyListing: DriveListing = { folder: null, path: [], items: [] };

const scopeLabels: Record<DriveScope, string> = { mine: '我的网盘', shared: '共享文件', trash: '回收站' };

function asAttachment(node: DriveNode): Attachment {
  return {
    name: node.name,
    storedName: node.storedName ?? node.id,
    size: node.size,
    mimeType: node.mimeType,
    url: node.url ?? '',
    previewUrl: node.previewUrl,
    inlineUrl: node.inlineUrl,
  };
}

// nodeSizeLabel is the size part of a row's details: a file's size, or a folder's
// file count and total size, followed by a separator ("" when there is nothing to show).
function nodeSizeLabel(node: DriveNode): string {
  const label = node.kind === 'file' ? formatSize(node.size) : folderSummary(node);
  return label ? `${label} · ` : '';
}

function percentOf(loaded: number, size: number): number {
  if (size <= 0) return 0;
  return Math.min(100, Math.floor((loaded / size) * 100));
}

export default function DrivePanel({ currentUser, reloadKey, onToast, onOpenFile }: Props) {
  const [scope, setScope] = useState<DriveScope>('mine');
  const [folderId, setFolderId] = useState('');
  const [listing, setListing] = useState<DriveListing>(emptyListing);
  const [loading, setLoading] = useState(false);
  const [search, setSearch] = useState('');
  const [results, setResults] = useState<DriveNode[] | null>(null);
  const [searching, setSearching] = useState(false);
  const [openMenu, setOpenMenu] = useState<string | null>(null);
  const [moving, setMoving] = useState<DriveNode | null>(null);
  // Open 外链 sheet: a node to link, or 'all' for every link the user has.
  const [linking, setLinking] = useState<DriveNode | 'all' | null>(null);
  const [uploads, setUploads] = useState<UploadTask[]>([]);
  const [dragging, setDragging] = useState(false);
  const controllers = useRef<Record<string, AbortController>>({});
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const photoInputRef = useRef<HTMLInputElement | null>(null);
  const folderInputRef = useRef<HTMLInputElement | null>(null);
  // One request per folder path, shared by every file headed there.
  const folderIds = useRef(new Map<string, Promise<string>>());
  const loadSeq = useRef(0);

  const load = useCallback(async () => {
    const seq = ++loadSeq.current;
    setLoading(true);
    try {
      const next = await listDrive(scope, folderId);
      if (seq === loadSeq.current) setListing(next);
    } catch (err) {
      if (seq !== loadSeq.current) return;
      onToast(err instanceof Error ? err.message : '加载失败');
      // The folder may have been deleted or unshared: fall back to the top level.
      if (folderId) setFolderId('');
    } finally {
      if (seq === loadSeq.current) setLoading(false);
    }
  }, [scope, folderId, onToast]);

  useEffect(() => {
    void load();
  }, [load, reloadKey]);

  useEffect(() => {
    setOpenMenu(null);
  }, [scope, folderId]);

  useEffect(() => {
    setSearch('');
  }, [scope]);

  // Search the whole drive (the current tab's scope) as the user types.
  useEffect(() => {
    const q = search.trim();
    if (!q || scope === 'trash') {
      setResults(null);
      setSearching(false);
      return;
    }
    const controller = new AbortController();
    setSearching(true);
    const timer = window.setTimeout(() => {
      searchDrive(scope, q, controller.signal)
        .then((listing) => setResults(listing.items))
        .catch((err) => {
          if (!controller.signal.aborted) onToast(err instanceof Error ? err.message : '搜索失败');
        })
        .finally(() => {
          if (!controller.signal.aborted) setSearching(false);
        });
    }, 250);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [search, scope, reloadKey, onToast]);

  const folder = listing.folder;
  const canEdit = scope !== 'trash' && (folder ? folder.owner === currentUser : scope === 'mine');
  const parentId = folder?.id ?? '';

  function patchUpload(id: string, patch: Partial<UploadTask>) {
    setUploads((current) => current.map((task) => (task.id === id ? { ...task, ...patch } : task)));
  }

  function enqueue(files: FileList | File[] | PickedFile[]) {
    const incoming: PickedFile[] = Array.from(files as ArrayLike<File | PickedFile>).map((entry) =>
      entry instanceof File ? { file: entry, dir: '' } : entry,
    );
    if (incoming.length === 0) return;
    if (!canEdit) {
      onToast('只能上传到自己的文件夹');
      return;
    }
    setUploads((current) => [
      ...current,
      ...incoming.map(({ file, dir }) => ({ id: crypto.randomUUID(), file, parentId, dir, loaded: 0, state: 'queued' as const })),
    ]);
  }

  function folderFor(base: string, dir: string): Promise<string> {
    if (!dir) return Promise.resolve(base);
    const key = `${base}|${dir}`;
    let pending = folderIds.current.get(key);
    if (!pending) {
      pending = ensureDriveFolder(base, dir).then((folder) => folder.id);
      // A failure must not stick: the next file (or a retry) asks again.
      pending.catch(() => folderIds.current.delete(key));
      folderIds.current.set(key, pending);
    }
    return pending;
  }

  // Queues everything from a dropped or picked folder, recreating its subfolders.
  function enqueuePicked(picked: Picked) {
    if (!canEdit) {
      onToast('只能上传到自己的文件夹');
      return;
    }
    if (picked.files.length === 0 && picked.emptyDirs.length === 0) {
      onToast(picked.folders > 0 ? '文件夹是空的' : '没有可上传的文件');
      return;
    }
    const base = parentId;
    if (picked.emptyDirs.length > 0) {
      void Promise.all(picked.emptyDirs.map((dir) => folderFor(base, dir)))
        .then(() => load())
        .catch((err) => onToast(err instanceof Error ? err.message : '创建文件夹失败'));
    }
    enqueue(picked.files);
    if (picked.folders > 0) onToast(`已加入 ${picked.folders} 个文件夹，共 ${picked.files.length} 个文件`);
  }

  // One upload at a time keeps the progress readable and the connection uncontended.
  useEffect(() => {
    if (uploads.some((task) => task.state === 'uploading')) return;
    const next = uploads.find((task) => task.state === 'queued');
    if (next) void runUpload(next);
  }, [uploads]);

  async function runUpload(task: UploadTask) {
    const controller = new AbortController();
    controllers.current[task.id] = controller;
    patchUpload(task.id, { state: 'uploading', error: undefined });
    try {
      let uploadId = task.uploadId;
      if (!uploadId) {
        // Same file as an interrupted upload (even before a page reload): continue it.
        const resumable = await findResumableUpload(task.file);
        if (resumable) {
          uploadId = resumable.id;
          patchUpload(task.id, { uploadId, loaded: resumable.offset });
        }
      }
      // Create the subfolder first, so a name clash shows up before any bytes are sent.
      const target = await folderFor(task.parentId, task.dir);
      uploadId = await uploadFile(task.file, {
        uploadId,
        signal: controller.signal,
        onUploadId: (id) => patchUpload(task.id, { uploadId: id }),
        onProgress: (loaded) => patchUpload(task.id, { loaded }),
      });
      await addDriveFile(target, uploadId);
      forgetUpload(task.file);
      setUploads((current) => current.filter((entry) => entry.id !== task.id));
      void load();
    } catch (err) {
      if (isAbortError(err)) {
        patchUpload(task.id, { state: 'paused' });
      } else {
        patchUpload(task.id, { state: 'error', error: sendErrorText(err).text });
      }
    } finally {
      delete controllers.current[task.id];
    }
  }

  function pauseUpload(task: UploadTask) {
    if (task.state === 'uploading') controllers.current[task.id]?.abort();
    else patchUpload(task.id, { state: 'paused' });
  }

  function cancelUpload(task: UploadTask) {
    controllers.current[task.id]?.abort();
    void discardUpload(task.file, task.uploadId);
    setUploads((current) => current.filter((entry) => entry.id !== task.id));
  }

  useEffect(() => {
    const active = controllers.current;
    return () => Object.values(active).forEach((controller) => controller.abort());
  }, []);

  function openPicker(input: React.RefObject<HTMLInputElement | null>) {
    notePickerOpened();
    input.current?.click();
  }

  async function newFolder() {
    const name = window.prompt('新建文件夹名称');
    if (!name?.trim()) return;
    try {
      await createDriveFolder(parentId, name.trim());
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '创建失败');
    }
  }

  async function rename(node: DriveNode) {
    setOpenMenu(null);
    const name = window.prompt('重命名', node.name);
    if (!name?.trim() || name.trim() === node.name) return;
    try {
      await updateDriveNode(node.id, { name: name.trim() });
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '重命名失败');
    }
  }

  async function toggleShare(node: DriveNode) {
    setOpenMenu(null);
    const visibility = node.visibility === 'shared' ? 'private' : 'shared';
    try {
      await updateDriveNode(node.id, { visibility });
      onToast(visibility === 'shared' ? (node.kind === 'folder' ? '已共享该文件夹及其中所有内容' : '已共享给所有人') : '已改为仅自己可见');
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '操作失败');
    }
  }

  async function remove(node: DriveNode) {
    setOpenMenu(null);
    const what = node.kind === 'folder' ? `文件夹“${node.name}”及其中所有内容` : `“${node.name}”`;
    if (!window.confirm(`把${what}移到回收站？30 天内可在回收站还原。`)) return;
    try {
      await deleteDriveNode(node.id);
      onToast('已移到回收站');
      setResults((current) => current?.filter((entry) => entry.id !== node.id) ?? null);
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '删除失败');
    }
  }

  async function restore(node: DriveNode) {
    try {
      const restored = await restoreDriveNode(node.id);
      const where = restored.location ? `“${restored.location}”` : '“我的网盘”';
      onToast(restored.name === node.name ? `已还原到${where}` : `已还原到${where}，并重命名为“${restored.name}”`);
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '还原失败');
    }
  }

  async function purge(node: DriveNode) {
    const what = node.kind === 'folder' ? `文件夹“${node.name}”及其中所有内容` : `“${node.name}”`;
    if (!window.confirm(`彻底删除${what}？此操作无法恢复。`)) return;
    try {
      await deleteDriveNode(node.id, true);
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '删除失败');
    }
  }

  async function emptyTrash() {
    if (!window.confirm(`彻底删除回收站中的全部 ${listing.items.length} 项？此操作无法恢复。`)) return;
    try {
      await emptyDriveTrash();
      onToast('回收站已清空');
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '清空失败');
    }
  }

  async function moveTo(node: DriveNode, targetId: string) {
    setMoving(null);
    if (targetId === node.parentId) return;
    try {
      await updateDriveNode(node.id, { parentId: targetId });
      onToast('已移动');
      void load();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '移动失败');
    }
  }

  function open(node: DriveNode) {
    setOpenMenu(null);
    if (node.kind === 'folder') {
      setSearch('');
      setFolderId(node.id);
    } else {
      onOpenFile(asAttachment(node));
    }
  }

  const searchActive = results !== null && search.trim() !== '';
  const items = searchActive ? results : listing.items;
  const rootLabel = scopeLabels[scope];

  function renderIcon(node: DriveNode) {
    if (node.kind === 'folder') return <div className="drive-icon folder"><FolderIcon /></div>;
    if (node.previewUrl) return <img className="drive-icon" src={node.previewUrl} alt="" loading="lazy" />;
    const kind = attachmentKind(asAttachment(node));
    return <div className={`drive-icon file-icon kind-${kind}`}>{kind === 'video' ? '▶' : fileExtension(node.name)}</div>;
  }

  function renderNode(node: DriveNode) {
    const mine = node.owner === currentUser;
    const shared = node.visibility === 'shared' || node.sharedByParent;
    const menuOpen = openMenu === node.id;
    return (
      <li key={node.id} className="drive-row">
        <div className="drive-row-main">
          <button type="button" className="drive-open" onClick={() => open(node)}>
            {renderIcon(node)}
            <span className="drive-text">
              <span className="drive-name">{node.name}</span>
              <span className="drive-meta">
                {nodeSizeLabel(node)}
                {formatTime(node.updatedAt)}
                {!mine && ` · ${node.owner}`}
                {searchActive && ` · 位于 ${node.location || rootLabel}`}
                {shared && <span className="drive-badge">{node.visibility === 'shared' ? '共享' : '随文件夹共享'}</span>}
              </span>
            </span>
          </button>
          <button type="button" className="ghost drive-more" onClick={() => setOpenMenu(menuOpen ? null : node.id)} aria-expanded={menuOpen} aria-label={`${node.name} 的操作`}>
            ⋯
          </button>
        </div>
        {menuOpen && (
          <div className="drive-actions">
            {node.kind === 'file' && node.url && (
              <a className="button secondary" href={node.url} download={node.name}>
                下载
              </a>
            )}
            {node.kind === 'folder' && (
              <a className="button secondary" href={driveZipUrl(node.id)} download={`${node.name}.zip`}>
                打包下载
              </a>
            )}
            {mine && (
              <>
                <button type="button" className="secondary" onClick={() => void rename(node)}>重命名</button>
                <button type="button" className="secondary" onClick={() => { setOpenMenu(null); setMoving(node); }}>移动</button>
                <button type="button" className="secondary" onClick={() => { setOpenMenu(null); setLinking(node); }}>外链</button>
                <button type="button" className="secondary" onClick={() => void toggleShare(node)} disabled={node.sharedByParent && node.visibility !== 'shared'} title={node.sharedByParent ? '所在文件夹已共享' : undefined}>
                  {node.visibility === 'shared' ? '取消共享' : '共享给所有人'}
                </button>
                <button type="button" className="danger ghost" onClick={() => void remove(node)}>删除</button>
              </>
            )}
            {!mine && node.kind === 'folder' && <span className="hint">共享内容只读</span>}
          </div>
        )}
      </li>
    );
  }

  function renderTrashNode(node: DriveNode) {
    return (
      <li key={node.id} className="drive-row">
        <div className="drive-row-main">
          <div className="drive-open static">
            {renderIcon(node)}
            <span className="drive-text">
              <span className="drive-name">{node.name}</span>
              <span className="drive-meta">
                {nodeSizeLabel(node)}
                删除于 {node.trashedAt ? formatTime(node.trashedAt) : ''} · 原位置 {node.location || '我的网盘'}
              </span>
            </span>
          </div>
        </div>
        <div className="drive-actions">
          <button type="button" className="secondary" onClick={() => void restore(node)}>还原</button>
          <button type="button" className="danger ghost" onClick={() => void purge(node)}>彻底删除</button>
        </div>
      </li>
    );
  }

  return (
    <section
      className={`card drive-card${dragging ? ' dragging' : ''}`}
      onDragOver={(event) => {
        if (!canEdit || !event.dataTransfer.types.includes('Files')) return;
        event.preventDefault();
        event.dataTransfer.dropEffect = 'copy';
        setDragging(true);
      }}
      onDragLeave={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setDragging(false);
      }}
      onDrop={(event) => {
        if (!canEdit) return;
        event.preventDefault();
        setDragging(false);
        void pickedFromDrop(event.dataTransfer)
          .then(enqueuePicked)
          .catch(() => onToast('无法读取拖入的内容'));
      }}
    >
      <div className="segmented" role="tablist" aria-label="网盘范围">
        {(['mine', 'shared', 'trash'] as const).map((value) => (
          <button
            key={value}
            type="button"
            role="tab"
            aria-selected={scope === value}
            className={scope === value ? 'active' : ''}
            onClick={() => {
              setScope(value);
              setFolderId('');
            }}
          >
            {scopeLabels[value]}
          </button>
        ))}
      </div>

      <nav className="drive-breadcrumbs" aria-label="当前位置">
        <button type="button" className="link-button" onClick={() => setFolderId('')} disabled={!folder}>
          {rootLabel}
        </button>
        {listing.path.map((node) => (
          <span key={node.id} className="drive-crumb">
            <span aria-hidden="true">/</span>
            <button type="button" className="link-button" onClick={() => setFolderId(node.id)} disabled={node.id === folder?.id}>
              {node.name}
            </button>
          </span>
        ))}
        {folder && folderSummary(folder) && <span className="hint drive-folder-summary">{folderSummary(folder)}</span>}
        {(loading || searching) && <span className="hint">{searching ? '搜索中…' : '加载中…'}</span>}
      </nav>

      <div className="drive-toolbar">
        {canEdit && (
          <>
            <button type="button" onClick={() => openPicker(fileInputRef)}>上传文件</button>
            <button type="button" className="secondary" onClick={() => openPicker(photoInputRef)}>上传照片</button>
            {supportsFolderPicker && !isIOS && (
              <button type="button" className="secondary" onClick={() => openPicker(folderInputRef)}>上传文件夹</button>
            )}
            <button type="button" className="secondary" onClick={() => void newFolder()}>新建文件夹</button>
            <input
              ref={(input) => {
                folderInputRef.current = input;
                // Not in React's typings; makes the picker choose a whole folder.
                input?.setAttribute('webkitdirectory', '');
              }}
              type="file"
              multiple
              hidden
              onChange={(event) => {
                if (event.target.files) enqueuePicked(pickedFromFolderInput(event.target.files));
                event.target.value = '';
              }}
            />
            <input
              ref={fileInputRef}
              type="file"
              multiple
              hidden
              onChange={(event) => {
                if (event.target.files) enqueue(event.target.files);
                event.target.value = '';
              }}
            />
            <input
              ref={photoInputRef}
              type="file"
              accept={PHOTO_ACCEPT}
              multiple
              hidden
              onChange={(event) => {
                if (event.target.files) enqueue(event.target.files);
                event.target.value = '';
              }}
            />
          </>
        )}
        {scope === 'mine' && !folder && (
          <button type="button" className="secondary" onClick={() => setLinking('all')}>我的外链</button>
        )}
        {folder && scope !== 'trash' && (
          <a className="button secondary" href={driveZipUrl(folder.id)} download={`${folder.name}.zip`}>
            打包下载
          </a>
        )}
        {scope === 'trash' ? (
          listing.items.length > 0 && (
            <>
              <span className="hint drive-trash-hint">删除的内容保留 30 天，之后自动彻底删除</span>
              <button type="button" className="danger ghost" onClick={() => void emptyTrash()}>清空回收站</button>
            </>
          )
        ) : (
          <input
            className="drive-filter"
            type="search"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder={scope === 'mine' ? '搜索我的网盘' : '搜索共享文件'}
            enterKeyHint="search"
          />
        )}
      </div>

      {uploads.length > 0 && (
        <ul className="drive-uploads" aria-label="上传队列">
          {uploads.map((task) => {
            const percent = percentOf(task.loaded, task.file.size);
            const status =
              task.state === 'uploading' ? `${percent}%` : task.state === 'queued' ? '等待中' : task.state === 'paused' ? `已暂停 ${percent}%` : `失败 ${percent}%`;
            return (
              <li key={task.id} className={`drive-upload ${task.state}`}>
                <div className="drive-upload-head">
                  <span className="drive-name" title={task.dir ? `${task.dir}/${task.file.name}` : task.file.name}>
                    {task.dir && <span className="drive-upload-dir">{task.dir}/</span>}
                    {task.file.name}
                  </span>
                  <span className="drive-meta">{formatSize(task.loaded)} / {formatSize(task.file.size)} · {status}</span>
                </div>
                <div className="progress-track" role="progressbar" aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent}>
                  <div className="progress-fill" style={{ width: `${percent}%` }} />
                </div>
                {task.error && <span className="drive-upload-error">{task.error}</span>}
                <div className="drive-upload-actions">
                  {task.state === 'uploading' || task.state === 'queued' ? (
                    <button type="button" className="secondary" onClick={() => pauseUpload(task)}>暂停</button>
                  ) : (
                    <button type="button" className="secondary" onClick={() => patchUpload(task.id, { state: 'queued' })}>
                      {task.loaded > 0 ? '继续上传' : '重试'}
                    </button>
                  )}
                  <button type="button" className="danger ghost" onClick={() => cancelUpload(task)}>取消</button>
                </div>
              </li>
            );
          })}
        </ul>
      )}

      {searchActive && <div className="hint">找到 {items.length} 项{items.length >= 100 ? '（仅显示前 100 项）' : ''}</div>}
      {items.length === 0 ? (
        <div className="empty">
          {searchActive
            ? '没有找到匹配的文件或文件夹'
            : scope === 'trash'
              ? '回收站是空的'
              : scope === 'shared' && !folder
                ? '还没有人共享文件'
                : canEdit
                  ? '这里还没有文件，点“上传文件”或拖拽文件到这里'
                  : '文件夹为空'}
        </div>
      ) : (
        <ul className="drive-list">{items.map(scope === 'trash' && !folder ? renderTrashNode : renderNode)}</ul>
      )}

      {linking && <DriveLinks node={linking === 'all' ? undefined : linking} onClose={() => setLinking(null)} onToast={onToast} />}
      {moving && <MoveDialog node={moving} onCancel={() => setMoving(null)} onMove={(target) => void moveTo(moving, target)} />}
    </section>
  );
}

type MoveProps = {
  node: DriveNode;
  onCancel: () => void;
  onMove: (targetFolderId: string) => void;
};

// MoveDialog browses the user's own folders to pick a destination.
function MoveDialog({ node, onCancel, onMove }: MoveProps) {
  const [folderId, setFolderId] = useState('');
  const [listing, setListing] = useState<DriveListing>(emptyListing);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    listDrive('mine', folderId)
      .then((next) => !cancelled && setListing(next))
      .catch((err) => !cancelled && setError(err instanceof Error ? err.message : '加载失败'));
    return () => {
      cancelled = true;
    };
  }, [folderId]);

  // A folder cannot go inside itself.
  const folders = listing.items.filter((item) => item.kind === 'folder' && item.id !== node.id);
  return (
    <div className="sheet-backdrop" onClick={onCancel}>
      <div className="sheet" role="dialog" aria-modal="true" aria-label="移动到" onClick={(e) => e.stopPropagation()}>
        <div className="sheet-header">
          <h2>移动“{node.name}”</h2>
          <button type="button" className="secondary" onClick={onCancel}>取消</button>
        </div>
        <nav className="drive-breadcrumbs">
          <button type="button" className="link-button" onClick={() => setFolderId('')} disabled={!folderId}>我的网盘</button>
          {listing.path.map((crumb) => (
            <span key={crumb.id} className="drive-crumb">
              <span aria-hidden="true">/</span>
              <button type="button" className="link-button" onClick={() => setFolderId(crumb.id)} disabled={crumb.id === folderId}>{crumb.name}</button>
            </span>
          ))}
        </nav>
        {error && <div className="error">{error}</div>}
        {folders.length === 0 ? (
          <div className="empty">没有子文件夹</div>
        ) : (
          <ul className="drive-list">
            {folders.map((folder) => (
              <li key={folder.id} className="drive-row">
                <button type="button" className="drive-open" onClick={() => setFolderId(folder.id)}>
                  <div className="drive-icon folder"><FolderIcon /></div>
                  <span className="drive-text"><span className="drive-name">{folder.name}</span></span>
                </button>
              </li>
            ))}
          </ul>
        )}
        <button type="button" className="block" onClick={() => onMove(folderId)} disabled={folderId === node.parentId}>
          移到这里
        </button>
      </div>
    </div>
  );
}
