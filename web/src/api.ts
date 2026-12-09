export type Session = {
  authenticated: boolean;
  username?: string;
  isAdmin?: boolean;
  bootstrapAdminUsername?: string;
};

export type UserRecord = {
  username: string;
  isAdmin: boolean;
  createdAt: string;
  updatedAt: string;
};

export type Attachment = {
  name: string;
  storedName: string;
  size: number;
  mimeType: string;
  url: string;
  previewUrl?: string;
  inlineUrl?: string;
};

export type Item = {
  id: string;
  message: string;
  createdAt: string;
  createdBy: string;
  visibility: 'shared' | 'private';
  source: 'web' | 'api';
  sourceName?: string;
  attachments: Attachment[];
};

async function request<T>(input: RequestInfo | URL, init?: RequestInit): Promise<T> {
  const response = await fetch(input, {
    credentials: 'include',
    ...init,
  });

  if (!response.ok) {
    let message = `请求失败：${response.status}`;
    try {
      const data = await response.json();
      if (typeof data?.error === 'string') {
        message = data.error;
      }
    } catch {
      // ignore
    }
    throw new Error(message);
  }

  if (response.status === 204) {
    return undefined as T;
  }

  return (await response.json()) as T;
}

export function getSession(): Promise<Session> {
  return request<Session>('/api/session');
}

export function login(username: string, password: string): Promise<void> {
  return request<void>('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username, password }),
  });
}

export function logout(): Promise<void> {
  return request<void>('/api/logout', { method: 'POST' });
}

export function listUsers(): Promise<UserRecord[]> {
  return request<UserRecord[]>('/api/users');
}

export function saveUser(username: string, password: string, isAdmin = false): Promise<void> {
  return request<void>('/api/users', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username, password, isAdmin }),
  });
}

export function changeOwnPassword(currentPassword: string, newPassword: string): Promise<void> {
  return request<void>('/api/users/change-password', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ currentPassword, newPassword }),
  });
}

export function deleteUser(username: string): Promise<void> {
  return request<void>(`/api/users/${encodeURIComponent(username)}`, {
    method: 'DELETE',
  });
}

export function listItems(): Promise<Item[]> {
  return request<Item[]>('/api/items');
}

// Creates an item from text plus finished resumable uploads (see uploader.ts).
export function createItemFromUploads(message: string, uploadIds: string[], visibility: 'shared' | 'private' = 'shared'): Promise<Item> {
  return request<Item>('/api/items', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ message: message.trim(), visibility, uploads: uploadIds }),
  });
}

export function deleteItem(id: string): Promise<void> {
  return request<void>(`/api/items/${id}`, {
    method: 'DELETE',
  });
}

export function updateItemVisibility(id: string, visibility: 'shared' | 'private'): Promise<Item> {
  return request<Item>(`/api/items/${id}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ visibility }),
  });
}

export type ApiToken = {
  id: string;
  name: string;
  createdAt: string;
  lastUsedAt?: string;
  token?: string;
};

export function listTokens(): Promise<ApiToken[]> {
  return request<ApiToken[]>('/api/tokens');
}

export function createToken(name: string): Promise<ApiToken> {
  return request<ApiToken>('/api/tokens', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name }),
  });
}

export function revokeToken(id: string): Promise<void> {
  return request<void>(`/api/tokens/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

export type DriveNode = {
  id: string;
  owner: string;
  parentId: string;
  kind: 'folder' | 'file';
  name: string;
  size: number;
  mimeType: string;
  visibility: 'shared' | 'private';
  sharedByParent: boolean;
  createdAt: string;
  updatedAt: string;
  storedName?: string;
  url?: string;
  previewUrl?: string;
  inlineUrl?: string;
  trashedAt?: string;
  // Folder path ("a/b") on search results and recycle-bin entries; empty = drive root.
  location?: string;
  // On folders in listings: files anywhere below the folder and the bytes they take on the server.
  fileCount?: number;
  totalSize?: number;
};

export type DriveListing = {
  folder: DriveNode | null;
  path: DriveNode[];
  items: DriveNode[];
};

export type DriveScope = 'mine' | 'shared' | 'trash';

export function listDrive(scope: DriveScope, folderId = ''): Promise<DriveListing> {
  const params = new URLSearchParams({ scope });
  if (folderId) params.set('folder', folderId);
  return request<DriveListing>(`/api/drive/list?${params}`);
}

function postJSON<T>(url: string, body: unknown, method = 'POST'): Promise<T> {
  return request<T>(url, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
}

export function createDriveFolder(parentId: string, name: string): Promise<DriveNode> {
  return postJSON<DriveNode>('/api/drive/folders', { parentId, name });
}

// ensureDriveFolder returns the folder at path ("a/b/c") below parentId, creating missing levels.
export function ensureDriveFolder(parentId: string, path: string): Promise<DriveNode> {
  return postJSON<DriveNode>('/api/drive/folders/ensure', { parentId, path });
}

export function addDriveFile(parentId: string, uploadId: string): Promise<DriveNode> {
  return postJSON<DriveNode>('/api/drive/files', { parentId, uploadId });
}

export function saveAttachmentToDrive(itemId: string, storedName: string, parentId = ''): Promise<DriveNode> {
  return postJSON<DriveNode>('/api/drive/save', { parentId, itemId, storedName });
}

export function updateDriveNode(id: string, patch: { name?: string; parentId?: string; visibility?: 'shared' | 'private' }): Promise<DriveNode> {
  return postJSON<DriveNode>(`/api/drive/nodes/${encodeURIComponent(id)}`, patch, 'PATCH');
}

// deleteDriveNode moves a node to the recycle bin, or deletes it for good with permanent.
export function deleteDriveNode(id: string, permanent = false): Promise<void> {
  return request<void>(`/api/drive/nodes/${encodeURIComponent(id)}${permanent ? '?permanent=1' : ''}`, { method: 'DELETE' });
}

export type DriveBatchAction = 'trash' | 'move' | 'copy' | 'restore' | 'purge';

export type DriveBatchResult = {
  done: number;
  failed: { id: string; name: string; error: string }[];
};

// batchDrive trashes, moves, copies, restores or purges several nodes; each succeeds or fails on its own.
export function batchDrive(action: DriveBatchAction, ids: string[], targetId = ''): Promise<DriveBatchResult> {
  return postJSON<DriveBatchResult>('/api/drive/batch', { action, ids, targetId });
}

export function restoreDriveNode(id: string): Promise<DriveNode> {
  return postJSON<DriveNode>('/api/drive/restore', { id });
}

export function emptyDriveTrash(): Promise<void> {
  return request<void>('/api/drive/trash', { method: 'DELETE' });
}

export function searchDrive(scope: 'mine' | 'shared', q: string, signal?: AbortSignal): Promise<DriveListing> {
  return request<DriveListing>(`/api/drive/search?${new URLSearchParams({ scope, q })}`, { signal });
}

export function driveZipUrl(id: string): string {
  return `/api/drive/zip/${encodeURIComponent(id)}`;
}

export type DriveLink = {
  id: string;
  token: string;
  // Path of the public page ("/s/<token>"); see linkAddress.
  url: string;
  nodeId: string;
  name: string;
  kind: 'folder' | 'file' | '';
  size: number;
  location: string;
  code: string;
  expiresAt?: string;
  // 0 is unlimited.
  maxDownloads: number;
  downloads: number;
  createdAt: string;
  status: 'active' | 'expired' | 'exhausted' | 'missing';
};

export function listDriveLinks(nodeId = ''): Promise<DriveLink[]> {
  const query = nodeId ? `?${new URLSearchParams({ node: nodeId })}` : '';
  return request<{ links: DriveLink[] }>(`/api/drive/links${query}`).then((data) => data.links);
}

export function createDriveLink(options: { nodeId: string; expiresDays: number; maxDownloads: number; withCode: boolean }): Promise<DriveLink> {
  return postJSON<DriveLink>('/api/drive/links', options);
}

export function revokeDriveLink(id: string): Promise<void> {
  return request<void>(`/api/drive/links/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

export function linkAddress(link: DriveLink): string {
  return `${window.location.origin}${link.url}`;
}
