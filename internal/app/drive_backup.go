package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Photo backup (备份相册) copies a phone's photos and videos into the user's drive, under
// 相册备份/<month taken>/.
//
//	GET  /api/drive/backup        → {"count","latest","availableBytes"}  what has been backed up so far
//	POST /api/drive/backup/check  {"files":[{"hash","alias","size"}]} → {"known":[hash],"removed":[hash]}
//	POST /api/drive/backup/files  multipart form: uploadId, hash, alias, month, takenOn, preview → {"node","availableBytes"}
//
// It is incremental. A file is recognized by its contents (driveContentHash), so one that
// was sent before is skipped whatever it is called now and wherever in the drive it has
// been moved to. iOS re-encodes a video every time it is picked in a web page, so a video's
// contents never match; the client therefore also sends an alias made from what does stay
// the same (name, time taken, length and picture size).
//
// known files are in the drive. removed ones were backed up earlier and have since been
// deleted there by the user, so the client leaves them out unless told otherwise.
//
// It is one-way: nothing here deletes anything. Photos removed from the phone to make room
// stay in the drive, which may then hold the only copy. So before a file counts as backed up
// it is checked against the hash taken on the phone and flushed to disk, and it is stored
// exactly as sent: HEIC is not turned into JPEG the way ordinary uploads are. Most computer
// browsers cannot show HEIC; the phone can, and sends a small JPEG along for them.

const (
	backupFolderName = "相册备份"
	// backupHashPiece must match HASH_PIECE in web/src/backup.ts.
	backupHashPiece = 4 << 20
	maxBackupCheck  = 500
	// maxDrivePreviewBytes bounds the JPEG a client sends along with a photo.
	maxDrivePreviewBytes = 4 << 20
	// backupDiskReserve is what a backup must leave free: a full disk would also stop the
	// database and whatever else runs on the server.
	backupDiskReserve = 3 << 30
)

type backupCandidate struct {
	Hash  string `json:"hash"`
	Alias string `json:"alias"`
	Size  int64  `json:"size"`
}

// driveContentHash is the SHA-256 over the SHA-256 digests of the file's successive 4 MiB
// pieces. Browsers can only hash whole buffers, and this keeps a 2 GB video out of memory.
func driveContentHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	total := sha256.New()
	for {
		piece := sha256.New()
		n, err := io.CopyN(piece, f, backupHashPiece)
		if n > 0 {
			total.Write(piece.Sum(nil))
		}
		if errors.Is(err, io.EOF) {
			return hex.EncodeToString(total.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// flushFile returns once the file is on the disk and would survive a power failure.
func flushFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func isContentHash(s string) bool {
	return len(s) == 2*sha256.Size && strings.Trim(s, "0123456789abcdef") == ""
}

// backupRoom returns how many more bytes a backup may store, or nil when the server cannot tell.
func (a *App) backupRoom() *int64 {
	free, ok := a.diskFree(a.cfg.DataDir)
	if !ok {
		return nil
	}
	room := max(free-backupDiskReserve, 0)
	return &room
}

func (a *App) backupSummary(w http.ResponseWriter, user authUser) {
	var summary struct {
		Count          int64  `json:"count"`
		Latest         string `json:"latest"` // day the newest backed-up photo was taken
		AvailableBytes *int64 `json:"availableBytes,omitempty"`
	}
	a.mu.RLock()
	err := a.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(taken_on), '') FROM drive_backups WHERE owner = ?`, user.Username).Scan(&summary.Count, &summary.Latest)
	a.mu.RUnlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	summary.AvailableBytes = a.backupRoom()
	writeJSON(w, http.StatusOK, summary)
}

func (a *App) checkBackup(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		Files []backupCandidate `json:"files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if len(body.Files) > maxBackupCheck {
		writeDriveError(w, newBadItemRequest(fmt.Sprintf("一次最多比对 %d 个文件", maxBackupCheck)))
		return
	}
	for _, f := range body.Files {
		if !isContentHash(f.Hash) || (f.Alias != "" && !isContentHash(f.Alias)) {
			writeDriveError(w, newBadItemRequest("文件校验值无效"))
			return
		}
	}
	if err := a.hashStoredDriveFiles(user.Username, body.Files); err != nil {
		writeDriveError(w, err)
		return
	}
	a.mu.RLock()
	known, removed, err := a.matchBackupsLocked(user.Username, body.Files)
	a.mu.RUnlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	result := map[string][]string{"known": {}, "removed": {}}
	for _, f := range body.Files {
		if known[f.Hash] != "" {
			result["known"] = append(result["known"], f.Hash)
		} else if removed[f.Hash] {
			result["removed"] = append(result["removed"], f.Hash)
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// addBackupFile turns a finished upload into a file under 相册备份, unless its contents are
// already in the drive (another device may have sent them meanwhile).
func (a *App) addBackupFile(w http.ResponseWriter, r *http.Request, user authUser) {
	r.Body = http.MaxBytesReader(w, r.Body, maxDrivePreviewBytes+64<<10)
	if err := r.ParseMultipartForm(maxDrivePreviewBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid form"})
		return
	}
	defer r.MultipartForm.RemoveAll()
	file := backupCandidate{Hash: r.FormValue("hash"), Alias: r.FormValue("alias")}
	if !isContentHash(file.Hash) || (file.Alias != "" && !isContentHash(file.Alias)) {
		writeDriveError(w, newBadItemRequest("文件校验值无效"))
		return
	}
	month, takenOn := r.FormValue("month"), r.FormValue("takenOn")
	if _, err := time.Parse("2006-01", month); err != nil {
		writeDriveError(w, newBadItemRequest("月份无效"))
		return
	}
	if _, err := time.Parse(time.DateOnly, takenOn); err != nil && takenOn != "" {
		writeDriveError(w, newBadItemRequest("拍摄日期无效"))
		return
	}
	if err := os.MkdirAll(a.driveDir(), 0o700); err != nil {
		writeDriveError(w, err)
		return
	}
	record, storedPath, size, err := a.claimUpload(r.FormValue("uploadId"), user, a.driveDir())
	if err != nil {
		writeDriveError(w, err)
		return
	}
	discard := func() {
		_ = os.Remove(storedPath)
		if err := a.removeUpload(record.ID); err != nil {
			log.Printf("drive backup: drop upload %s: %v", record.ID, err)
		}
		a.uploadLocks.forget(record.ID)
	}
	actual, err := driveContentHash(storedPath)
	if err != nil {
		_ = os.Remove(storedPath)
		writeDriveError(w, err)
		return
	}
	if actual != file.Hash {
		discard()
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "收到的内容与手机上的不一致，需要重传"})
		return
	}
	if err := flushFile(storedPath); err != nil {
		_ = os.Remove(storedPath)
		writeDriveError(w, err)
		return
	}

	attachment := Attachment{Name: record.Name, StoredName: filepath.Base(storedPath), Size: size, MimeType: detectMimeType(record.MimeType, record.Name, storedPath)}
	a.mu.Lock()
	node, duplicate, err := func() (DriveNode, bool, error) {
		known, _, err := a.matchBackupsLocked(user.Username, []backupCandidate{file})
		if err != nil {
			return DriveNode{}, false, err
		}
		if id := known[file.Hash]; id != "" {
			node, err := a.getDriveNodeLocked(id)
			return node, true, err
		}
		folder, _, err := a.ensureDriveFolderLocked(r.Context(), user, "", []string{backupFolderName, month})
		if err != nil {
			return DriveNode{}, false, err
		}
		node, err := a.insertDriveFileLocked(r.Context(), user, folder.ID, attachment, storedPath, record.ID,
			&backupRecord{Hash: file.Hash, Alias: file.Alias, TakenOn: takenOn})
		return node, false, err
	}()
	a.mu.Unlock()
	if err != nil {
		_ = os.Remove(storedPath)
		writeDriveError(w, err)
		return
	}
	status := http.StatusOK
	if duplicate {
		discard()
	} else {
		status = http.StatusCreated
		_ = os.Remove(a.uploadPartPath(record.ID))
		a.uploadLocks.forget(record.ID)
		a.saveDrivePreview(node, backupPreview(r))
		a.notifyDrive(user.Username, node.ParentID)
	}
	a.fillDriveURLs(&node)
	writeJSON(w, status, struct {
		Node           DriveNode `json:"node"`
		AvailableBytes *int64    `json:"availableBytes,omitempty"`
	}{node, a.backupRoom()})
}

// matchBackupsLocked looks files up in the user's drive. known maps the hash of each file
// that is there to its node; removed holds the hashes of those that were backed up before
// but are no longer in the drive, or only in the recycle bin.
func (a *App) matchBackupsLocked(owner string, files []backupCandidate) (known map[string]string, removed map[string]bool, err error) {
	known, removed = map[string]string{}, map[string]bool{}
	if len(files) == 0 {
		return known, removed, nil
	}
	var hashes, aliases []string
	for _, f := range files {
		hashes = append(hashes, f.Hash)
		if f.Alias != "" {
			aliases = append(aliases, f.Alias)
		}
	}
	// Contents each file may be stored as: its own, and those recorded under its alias.
	backedUp := map[string]bool{}
	byAlias := map[string][]string{}
	collect := func(column string, values []string) error {
		if len(values) == 0 {
			return nil
		}
		rows, err := a.db.Query(`SELECT hash, alias FROM drive_backups WHERE owner = ? AND `+column+` IN (`+sqlPlaceholders(len(values))+`)`, sqlArgs(owner, values)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var hash, alias string
			if err := rows.Scan(&hash, &alias); err != nil {
				return err
			}
			if column == "hash" {
				backedUp[hash] = true
			} else {
				byAlias[alias] = append(byAlias[alias], hash)
				hashes = append(hashes, hash)
			}
		}
		return rows.Err()
	}
	if err := collect("hash", hashes); err != nil {
		return nil, nil, err
	}
	if err := collect("alias", aliases); err != nil {
		return nil, nil, err
	}
	live, err := a.liveDriveHashesLocked(owner, hashes)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		for _, hash := range append([]string{f.Hash}, byAlias[f.Alias]...) {
			if id := live[hash]; id != "" {
				known[f.Hash] = id
				break
			}
		}
		if known[f.Hash] == "" && (backedUp[f.Hash] || len(byAlias[f.Alias]) > 0) {
			removed[f.Hash] = true
		}
	}
	return known, removed, nil
}

// liveDriveHashesLocked maps those of the given content hashes that the user has in the
// drive to a node holding them. Trashing marks only the top node, so every ancestor counts.
func (a *App) liveDriveHashesLocked(owner string, hashes []string) (map[string]string, error) {
	rows, err := a.db.Query(`WITH RECURSIVE up(hash, node, parent, trashed, depth) AS (
			SELECT content_hash, id, parent_id, trashed_at != '', 0 FROM drive_nodes
			WHERE owner = ? AND content_hash IN (`+sqlPlaceholders(len(hashes))+`)
			UNION ALL
			SELECT up.hash, up.node, d.parent_id, d.trashed_at != '', up.depth + 1
			FROM up JOIN drive_nodes d ON d.id = up.parent
			WHERE NOT up.trashed AND up.depth < ?
		) SELECT hash, node FROM up WHERE parent = '' AND NOT trashed`, append(sqlArgs(owner, hashes), maxDriveDepth)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	live := map[string]string{}
	for rows.Next() {
		var hash, id string
		if err := rows.Scan(&hash, &id); err != nil {
			return nil, err
		}
		live[hash] = id
	}
	return live, rows.Err()
}

// hashStoredDriveFiles fills in the content hash of drive files that did not come from a
// backup (ordinary uploads) and could be one of files because the size matches. That way
// photos uploaded by hand are recognized too, without hashing the whole drive up front.
func (a *App) hashStoredDriveFiles(owner string, files []backupCandidate) error {
	if len(files) == 0 {
		return nil
	}
	args := []any{owner}
	for _, f := range files {
		args = append(args, f.Size)
	}
	a.mu.RLock()
	stored := map[string]string{} // node id → stored name
	err := func() error {
		rows, err := a.db.Query(`SELECT id, stored_name FROM drive_nodes
			WHERE owner = ? AND content_hash = '' AND kind = 'file' AND stored_name != '' AND trashed_at = '' AND size IN (`+sqlPlaceholders(len(files))+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			stored[id] = name
		}
		return rows.Err()
	}()
	a.mu.RUnlock()
	if err != nil {
		return err
	}
	for id, name := range stored {
		hash, err := driveContentHash(filepath.Join(a.driveDir(), name))
		if err != nil {
			log.Printf("drive backup: hash %s: %v", name, err)
			continue
		}
		a.mu.Lock()
		_, err = a.db.Exec(`UPDATE drive_nodes SET content_hash = ? WHERE id = ?`, hash, id)
		a.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func sqlArgs(owner string, values []string) []any {
	args := make([]any, 0, len(values)+1)
	args = append(args, owner)
	for _, value := range values {
		args = append(args, value)
	}
	return args
}

// Previews: a JPEG next to a drive image that most browsers cannot show (HEIC). They live
// in DATA_DIR/previews, outside files/, because they are not worth space in the backups.

func (a *App) drivePreviewPath(storedName string) string {
	return filepath.Join(a.cfg.DataDir, "previews", storedName+".jpg")
}

func (a *App) hasDrivePreview(n *DriveNode) bool {
	if n.StoredName == "" || !strings.HasPrefix(strings.ToLower(n.MimeType), "image/") {
		return false
	}
	_, err := os.Stat(a.drivePreviewPath(n.StoredName))
	return err == nil
}

// backupPreview returns the JPEG sent along with a photo, or nil without a usable one.
func backupPreview(r *http.Request) []byte {
	file, _, err := r.FormFile("preview")
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil || http.DetectContentType(data) != "image/jpeg" {
		return nil
	}
	return data
}

// saveDrivePreview stores jpeg as node's preview. Without one it converts a HEIC file here
// if the server has the tool. A failure costs only the preview, never the photo.
func (a *App) saveDrivePreview(node DriveNode, jpeg []byte) {
	if isSafePreviewMimeType(node.MimeType) || (jpeg == nil && !isHEIC(node.MimeType, node.Name)) {
		return
	}
	target := a.drivePreviewPath(node.StoredName)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		log.Printf("drive backup: preview: %v", err)
		return
	}
	if jpeg != nil {
		if err := os.WriteFile(target, jpeg, 0o600); err != nil {
			_ = os.Remove(target)
			log.Printf("drive backup: preview: %v", err)
		}
		return
	}
	if converted, ok := convertHEICToJPEG(filepath.Join(a.driveDir(), node.StoredName)); ok {
		if err := os.Rename(converted, target); err != nil {
			_ = os.Remove(converted)
			log.Printf("drive backup: preview: %v", err)
		}
	}
}
