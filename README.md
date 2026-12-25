# Shared Clipboard

A lightweight self-hosted browser clipboard for text snippets, images, and file attachments.

Shared Clipboard is designed for the simple case of moving content between your own devices or a small trusted team, without turning the tool into a full chat app or a heavy knowledge platform.

## Highlights

- Browser-based access across phones, tablets, and desktops
- Login-protected workspace with persistent session cookies
- Text items with optional file attachments
- Image preview and file download in the web UI
- Shared and private item visibility modes
- Multi-user management for admin accounts
- User password change flow
- SQLite-backed metadata storage
- Attachment files stored on local disk
- Delete operations remove server-side stored content
- One-click copy of message text to the system clipboard
- Reverse-proxy-friendly deployment model for HTTPS

## Stack

- **Backend:** Go
- **Frontend:** React + Vite + TypeScript
- **Metadata store:** SQLite
- **Attachment storage:** local filesystem
- **Deployment style:** Linux + systemd + reverse proxy

## Repository layout

```text
.
├── cmd/server/                  # application entrypoint
├── internal/app/                # HTTP handlers, auth, storage, business logic
├── web/                         # React frontend
├── deploy/                      # example deployment assets
├── scripts/local-smoke.sh       # end-to-end local smoke test
└── README.md
```

## Features

### Core clipboard flow
- Create text entries from the browser
- Dropping a folder onto the clipboard adds the files inside it
- Upload one or more attachments with an entry, with per-file and overall progress bars
- Resumable uploads (up to 2 GB per file): files go up in 2 MB chunks; dropped connections retry automatically, a paused or failed upload continues from where it stopped (also after a page reload, by re-selecting the same file)
- New entries default to private ("仅自己"); the list opens on the private tab
- In-app viewer for images, PDF, text, audio and video; everything else via share/download
- Copy images and text files to the clipboard; share any file through the system share sheet (iOS: Copy / Save to Files / other apps)
- Live updates: other devices see new and deleted items within a second (Server-Sent Events)
- Content type detection on upload (extension, then file signature) when the client sends a generic type
- Mobile-first UI that works as an iPhone home-screen web app
- Appearance settings per device (设置 → 外观): six themes (护眼米黄 by default, 纸白, 暖墨, 午夜蓝, 纯黑, or follow the system), seven accent colors and a larger text size
- Delete items together with their stored files

### Drive (网盘)
- Per-user folder tree next to the clipboard ("剪贴板 | 网盘" switch): upload, new folder, rename, move, delete
- 多选 (multi-select) in any folder, in search results and in the recycle bin: tick items (全选 for all, shift-click for a range) and move, copy or delete them together (还原 or 彻底删除 in the bin); copying a folder copies everything in it, and shared items can be copied into your own drive. Copies share the stored file on disk, so they take no extra space
- Upload whole folders ("上传文件夹" or drag a folder in): subfolders are recreated, a folder whose name already exists is merged into, and .DS_Store / Thumbs.db / desktop.ini are skipped
- Search by name across the whole drive (own files, or everything shared), each result showing its folder path
- Every folder shows how many files it holds and the space they take on the server ("12 个文件 · 3.4 MB"), counting subfolders and leaving out what is in the recycle bin; the folder you are in shows the same next to its path
- Download any folder as a .zip (streamed; images, video and archives are stored uncompressed)
- Recycle bin (回收站): deleting moves a file or folder there for 30 days; restore puts it back in its folder (or the root if that folder is gone), "彻底删除" / "清空回收站" remove it for good
- Files up to 2 GB through the same resumable chunked uploads, with an upload queue showing per-file progress, pause / continue / cancel
- Everything is private by default; a file or folder can be shared with everyone, and a shared folder shares everything inside it, read-only for other users ("共享文件")
- Public links (外链) for files and folders: anyone with the link can download without logging in (a folder comes as a .zip). Links are `/s/<128-bit random token>`, so they cannot be guessed; each can expire after 1/7/30 days, allow a limited number of downloads, and need a 4-character 提取码. Opening the link only shows a landing page (so chat-app previews and mail scanners use up nothing); the download happens when 下载 is pressed. Expired, revoked, used-up and deleted links all give the same 404, wrong codes and unknown links are rate-limited per IP, and the pages send `noindex` and `no-referrer`. "我的外链" lists every link with its download count, to copy or revoke
- "存网盘" on any clipboard attachment keeps a copy in the drive (hard link, no extra space) that outlives the clipboard item
- Drive files live in `DATA_DIR/files/drive/`, so the backup job includes them

### Photo backup (备份手机相册)
- On a phone the drive starts with a backup card: pick photos and videos in the system photo picker, as many as you like, and the rest is automatic. A web page cannot read the photo library by itself, so this one step remains
- Incremental: files are recognized by their contents, so whatever was sent before is skipped, also after it was renamed or moved in the drive. Photos uploaded to the drive by hand count too
- One-way: deleting photos on the phone never touches the drive. A photo that was deleted in the drive is not sent again unless you ask for it ("重新传")
- Stored under `相册备份/<month taken>/` exactly as the phone hands them over: HEIC stays HEIC, with a JPEG preview for browsers that cannot show it
- Shows what is left (files, size, time), keeps the screen on, and carries on by itself after a lost connection, a locked phone or a server restart. If the page was closed, picking the same photos again continues where it stopped
- A file counts as backed up only after its hash matched the one taken on the phone and it was flushed to disk. Files that failed are listed, with a warning not to delete them from the phone
- The server keeps 3 GB of disk space free; what does not fit is listed as failed
- Limits set by iOS: web pages get only the still picture of a Live Photo, and a re-encoded copy of each video instead of the original. As those copies differ every time, videos are recognized by name, time taken, length and picture size; an edit that changes none of these is not noticed

### Authentication and access
- Username/password login
- Persistent cookie-based browser session
- Admin-managed user creation and deletion
- Password change for the current user
- Revocable server-side session handling
- Personal API tokens for iOS Shortcuts, scripts and CLIs (shown once, stored hashed, revocable)

## HTTP API for Shortcuts and scripts

Create a token in the web UI under **Settings → API tokens**, then send it as `Authorization: Bearer <token>`.
Bearer requests skip the browser Origin check. Tokens only reach the clipboard endpoints (items, files, previews, events, latest): account endpoints (users, passwords, tokens) return 403 for token requests, even for an admin's token.

```bash
TOKEN=scb_...
# items sent with a token are private (only you can see them) unless you add visibility=shared;
# you can switch any of your own items between shared and private in the web UI.
# send text (multipart, urlencoded or JSON bodies are accepted)
curl -H "Authorization: Bearer $TOKEN" -F message="hello" https://clipboard.example.com/api/items
# send a file; add -F visibility=shared to share it with everyone right away
curl -H "Authorization: Bearer $TOKEN" -F attachments=@report.pdf https://clipboard.example.com/api/items
# newest item: its text, or the first attachment's bytes when it has no text (?format=json for the full item)
curl -H "Authorization: Bearer $TOKEN" https://clipboard.example.com/api/latest
```

Every item carries `source` (`web` or `api`); API items also carry `sourceName`, the token's name at upload time, shown as "来自 …" in the web UI.

`PATCH /api/items/{id}` with `{"visibility":"shared"}` or `{"visibility":"private"}` switches an item's visibility; only its author may do so.

Large files can be sent resumably (this is what the web UI does):

```bash
# 1. start: returns {"id": "...", "offset": 0, ...}
curl -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"video.mp4","size":31457280,"mimeType":"video/mp4"}' https://clipboard.example.com/api/uploads
# 2. send bytes from Upload-Offset onward, in one or more PUTs; a 409 reply carries the server's offset
curl -H "Authorization: Bearer $TOKEN" -H 'Upload-Offset: 0' -T video.mp4 https://clipboard.example.com/api/uploads/$ID
# after an interruption, GET /api/uploads/$ID returns the current offset; DELETE abandons the upload
# 3. attach the finished upload(s) to a new item
curl -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"message":"","uploads":["'$ID'"]}' https://clipboard.example.com/api/items
```

The drive API takes the same finished uploads: `POST /api/drive/files` with `{"parentId":"","uploadId":"..."}`
(`parentId` empty = drive root). Also `GET /api/drive/list?scope=mine|shared&folder=ID`, `POST /api/drive/folders`
`{"parentId","name"}`, `POST /api/drive/folders/ensure` `{"parentId","path":"a/b"}` (reuse or create each level), `PATCH /api/drive/nodes/{id}` with `name`, `parentId` or `visibility`, `DELETE /api/drive/nodes/{id}`
(to the recycle bin; `?permanent=1` deletes for good), `GET /api/drive/list?scope=trash`, `POST /api/drive/restore` `{"id"}`,
`DELETE /api/drive/trash` (empty the bin), `GET /api/drive/search?scope=mine|shared&q=...` and `GET /api/drive/zip/{folderId}`.
Folders in list, search and recycle-bin responses carry `fileCount` and `totalSize` (bytes), counted over everything below them.

The photo backup asks which files are new with `POST /api/drive/backup/check` `{"files":[{"hash","alias","size"}]}` (up to 500), which
returns `{"known":[hash],"removed":[hash]}`; `removed` were backed up before and have since been deleted in the drive. It then
files each finished upload with `POST /api/drive/backup/files`, a multipart form with `uploadId`, `hash`, `month` (`2026-12`) and
optionally `takenOn` (`2026-12-25`), `alias` and `preview` (a JPEG). `GET /api/drive/backup` returns `count`, `latest` and
`availableBytes`. `hash` is the SHA-256 of the SHA-256 digests of the file's successive 4 MiB pieces, in hex; `alias` is any other
SHA-256 that stays the same when the file is re-encoded.

Partial uploads live in `DATA_DIR/uploads` (not backed up) and are dropped after 24 hours without progress.

`GET /api/events` is a Server-Sent Events stream of `item` events (`{"type":"item.created","id":"..."}`; also `item.updated`, `item.deleted`), filtered to the items the caller may see.

### Storage model
- SQLite stores users, items, attachment metadata, and sessions
- Uploaded files are written to disk under the data directory
- Deleting an item removes its associated server-side files

## Quick start for local development

### 1) Build the frontend

```bash
cd web
npm ci
npm run build
cd ..
```

### 2) Start the backend

```bash
APP_ADDR=:8080 \
APP_DATA_DIR=./data \
APP_STATIC_DIR=./web/dist \
APP_BOOTSTRAP_ADMIN_USERNAME=admin \
APP_BOOTSTRAP_ADMIN_PASSWORD=change-me \
APP_SESSION_SECRET=replace-with-a-long-random-secret \
APP_PUBLIC_BASE_URL=http://127.0.0.1:8080 \
APP_ALLOWED_ORIGINS=http://127.0.0.1:8080 \
APP_COOKIE_SECURE=false \
APP_ALLOW_INSECURE_HTTP=true \
go run ./cmd/server
```

Then open:

- `http://127.0.0.1:8080`

### Local environment variables

| Variable | Required | Purpose |
|---|---:|---|
| `APP_ADDR` | no | Listen address, default `:2053` |
| `APP_DATA_DIR` | yes | Directory for SQLite data and uploaded files |
| `APP_STATIC_DIR` | no | Built frontend directory, default `./web/dist` |
| `APP_BOOTSTRAP_ADMIN_USERNAME` | yes | Initial admin username |
| `APP_BOOTSTRAP_ADMIN_PASSWORD` | yes | Initial admin password |
| `APP_SESSION_SECRET` | yes | Secret used for session security |
| `APP_PUBLIC_BASE_URL` | no | Public base URL used for origin validation |
| `APP_ALLOWED_ORIGINS` | no | Comma-separated allowed origins |
| `APP_COOKIE_SECURE` | no | Set `false` for local HTTP development |
| `APP_ALLOW_INSECURE_HTTP` | no | Set `true` only when intentionally serving plain HTTP |
| `APP_TLS_CERT` | conditional | TLS certificate path when the app serves HTTPS directly |
| `APP_TLS_KEY` | conditional | TLS private key path when the app serves HTTPS directly |

## Testing

### Backend tests

```bash
go test ./...
```

### Frontend build verification

```bash
cd web
npm ci
npm run build
```

### Smoke test

```bash
./scripts/local-smoke.sh
```

The smoke test boots a temporary local server, logs in, creates an item with an attachment, checks user management, and confirms the SQLite database is created.

## Deployment overview

Deployment examples are provided in `deploy/` as sanitized templates.

Typical production layout:

1. Build frontend assets in `web/dist`
2. Build the Go binary
3. Deploy assets and binary to the target server
4. Configure environment variables in a local `.env` file on the server
5. Run the app behind a reverse proxy such as Caddy or Nginx
6. Expose HTTPS at the proxy layer

### Included deployment assets

- `deploy/shared-clipboard.env.example` — example environment file with placeholders
- `deploy/shared-clipboard.service` — systemd service template
- `deploy/Caddyfile` — reverse proxy example
- `deploy/deploy.sh` — example build/upload helper script
- `deploy/backup.sh` + `deploy/shared-clipboard-backup.{service,timer}` — daily snapshot (SQLite online backup + hard-linked copy of `files/`, 14 days kept by default)

### Backups

Install `deploy/backup.sh` as `/opt/shared-clipboard/backup.sh`, create `/var/backups/shared-clipboard` owned by the service user (mode 700), install the two units into `/etc/systemd/system`, then `systemctl enable --now shared-clipboard-backup.timer`. Each run writes `/var/backups/shared-clipboard/<timestamp>/{clipboard.db,files/}` and points `latest` at it. Stored files are hard-linked, so snapshots take up no space of their own as long as the data and the backups are on the same file system. JPEG previews of HEIC photos (`DATA_DIR/previews`) are not included.

To restore: stop the service, copy `clipboard.db` and `files/` from a snapshot into the data directory (removing any `clipboard.db-wal`/`-shm`), fix ownership, and start the service again.

### HEIC photos

iPhones copy and save photos as HEIC, which most browsers cannot show. If `heif-convert` (or `heif-dec`) is on the server's `PATH`, HEIC uploads are converted to JPEG on arrival and existing HEIC attachments are converted at startup. On Debian/Ubuntu: `apt install libheif-examples libheif-plugin-libde265` (the plugin provides the HEVC decoder). Without it, HEIC files are stored and downloadable as-is. The photo backup always keeps the HEIC file and uses the converter only for the preview, when the phone did not send one.

### Reverse proxy note

If TLS is terminated by Caddy or another proxy and the Go app listens only on localhost, `APP_ALLOW_INSECURE_HTTP=true` can be acceptable for the internal hop between proxy and app. For direct public serving without a reverse proxy, provide `APP_TLS_CERT` and `APP_TLS_KEY` instead.

## Privacy and security notes

- This public repository intentionally uses placeholder hostnames, usernames, secrets, and deployment values
- Do **not** commit populated environment files, runtime databases, uploaded files, or build artifacts
- Use a long random value for `APP_SESSION_SECRET`
- Use HTTPS in real deployments
- Restrict `APP_ALLOWED_ORIGINS` to the exact origins that should access the service
- Treat uploaded files as user content and store them on trusted infrastructure only

## Open-source repository policy

The repo is prepared for public sharing:

- real deployment IPs/domains are removed
- local secret files are ignored
- generated assets and local runtime directories are ignored
- example configuration keeps only safe placeholders

## Roadmap ideas

- upload progress
- per-item expiry / burn-after-reading
- optional per-user quotas
- richer admin audit visibility
- deployment automation improvements

## License

MIT — see [LICENSE](LICENSE).
