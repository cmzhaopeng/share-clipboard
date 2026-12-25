package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The drive is a per-user folder tree of files, next to the clipboard. A node is private
// to its owner unless it, or one of its ancestor folders, is shared with everyone; shared
// nodes are read-only for other users. Files are stored as DATA_DIR/files/drive/<stored name>
// (inside files/, so the backup job picks them up) and arrive through resumable uploads.
//
//	GET    /api/drive/list?scope=mine|shared&folder=ID   folder contents (+ breadcrumb path)
//	POST   /api/drive/folders   {"parentId","name"}
//	POST   /api/drive/folders/ensure {"parentId","path":"a/b/c"}  folder upload: reuse or create each level
//	POST   /api/drive/files     {"parentId","uploadId"}    finished upload → file node
//	POST   /api/drive/save      {"parentId","itemId","storedName"}  copy a clipboard attachment
//	GET    /api/drive/backup, POST /api/drive/backup/check, /api/drive/backup/files  photo backup (drive_backup.go)
//	PATCH  /api/drive/nodes/ID  {"name"} | {"parentId"} | {"visibility"}
//	DELETE /api/drive/nodes/ID  move to the recycle bin (?permanent=1 deletes for good)
//	POST   /api/drive/batch     {"action":"trash"|"move"|"copy","ids","targetId"}  several nodes at once (drive_batch.go)
//	GET    /api/drive/list?scope=trash      the recycle bin; POST /api/drive/restore {"id"}; DELETE /api/drive/trash empties it
//	GET    /api/drive/search?scope=mine|shared&q=TEXT   names matching anywhere in the drive
//	GET    /api/drive/zip/ID                a folder and everything in it as a .zip
//	GET    /api/drive/files/ID[?inline=1], /api/drive/previews/ID
//	GET    /api/drive/links[?node=ID]  the user's public links; POST /api/drive/links; DELETE /api/drive/links/ID
//
// Trashing marks only the top node (trashed_at); everything below it becomes unreachable
// through that ancestor and comes back with it on restore.

const (
	driveFolder       = "folder"
	driveFile         = "file"
	maxDriveDepth     = 64
	maxDriveNameBytes = 255
)

var (
	errDriveNotFound = errors.New("not found")
	errDriveConflict = errors.New("同一文件夹中已有同名项目")
)

type DriveNode struct {
	ID         string `json:"id"`
	Owner      string `json:"owner"`
	ParentID   string `json:"parentId"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	MimeType   string `json:"mimeType"`
	Visibility string `json:"visibility"`
	// SharedByParent is set when an ancestor folder is shared, which makes this node visible to everyone.
	SharedByParent bool      `json:"sharedByParent"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
	StoredName     string    `json:"storedName,omitempty"`
	TrashedAt      string    `json:"trashedAt,omitempty"`
	// ContentHash identifies the file's contents for photo backups (see driveContentHash);
	// "" until something needed it.
	ContentHash string `json:"-"`
	// Location is the folder path ("a/b") shown for search results and recycle-bin entries.
	Location   string `json:"location,omitempty"`
	URL        string `json:"url,omitempty"`
	PreviewURL string `json:"previewUrl,omitempty"`
	InlineURL  string `json:"inlineUrl,omitempty"`
	// FileCount and TotalSize are set on folders in listings: the files anywhere below the
	// folder and the bytes they take on the server (see drive_stats.go).
	FileCount *int64 `json:"fileCount,omitempty"`
	TotalSize *int64 `json:"totalSize,omitempty"`
}

type driveListing struct {
	Folder *DriveNode  `json:"folder"`
	Path   []DriveNode `json:"path"`
	Items  []DriveNode `json:"items"`
}

func (a *App) driveDir() string {
	return filepath.Join(a.cfg.DataDir, "files", "drive")
}

func (n *DriveNode) sharedEffective() bool {
	return n.Visibility == visibilityShared || n.SharedByParent
}

func (a *App) fillDriveURLs(n *DriveNode) {
	if n.Kind != driveFile {
		return
	}
	n.URL = "/api/drive/files/" + n.ID
	if isSafePreviewMimeType(n.MimeType) || a.hasDrivePreview(n) {
		n.PreviewURL = "/api/drive/previews/" + n.ID
	}
	if _, ok := inlineContentType(n.MimeType); ok {
		n.InlineURL = "/api/drive/files/" + n.ID + "?inline=1"
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

const driveColumns = `id, owner, parent_id, kind, name, size, mime_type, stored_name, visibility, created_at, updated_at, content_hash, trashed_at`

func scanDriveNode(row rowScanner) (DriveNode, error) {
	var n DriveNode
	var createdAt, updatedAt string
	if err := row.Scan(&n.ID, &n.Owner, &n.ParentID, &n.Kind, &n.Name, &n.Size, &n.MimeType, &n.StoredName, &n.Visibility, &createdAt, &updatedAt, &n.ContentHash, &n.TrashedAt); err != nil {
		return DriveNode{}, err
	}
	n.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	n.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
	return n, nil
}

func (a *App) getDriveNodeLocked(id string) (DriveNode, error) {
	n, err := scanDriveNode(a.db.QueryRow(`SELECT `+driveColumns+` FROM drive_nodes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return DriveNode{}, errDriveNotFound
	}
	return n, err
}

// driveChainLocked returns the node's ancestors from the root down, followed by the node itself.
func (a *App) driveChainLocked(id string) ([]DriveNode, error) {
	var chain []DriveNode
	for current := id; current != ""; {
		if len(chain) >= maxDriveDepth {
			return nil, errors.New("folder tree too deep")
		}
		n, err := a.getDriveNodeLocked(current)
		if err != nil {
			return nil, err
		}
		chain = append([]DriveNode{n}, chain...)
		current = n.ParentID
	}
	for i := 1; i < len(chain); i++ {
		chain[i].SharedByParent = chain[i-1].sharedEffective()
	}
	return chain, nil
}

func chainTrashed(chain []DriveNode) bool {
	for _, n := range chain {
		if n.TrashedAt != "" {
			return true
		}
	}
	return false
}

func chainLocation(chain []DriveNode) string {
	names := make([]string, 0, len(chain))
	for _, n := range chain {
		names = append(names, n.Name)
	}
	return strings.Join(names, "/")
}

// visibleDriveNodeLocked loads a node the user may read: their own, or one shared with everyone.
// The returned path starts at the topmost folder the user may see.
func (a *App) visibleDriveNodeLocked(id string, user authUser) (DriveNode, []DriveNode, error) {
	if !isUploadID(id) {
		return DriveNode{}, nil, errDriveNotFound
	}
	chain, err := a.driveChainLocked(id)
	if err != nil {
		return DriveNode{}, nil, err
	}
	if chainTrashed(chain) {
		return DriveNode{}, nil, errDriveNotFound
	}
	node := chain[len(chain)-1]
	if node.Owner == user.Username {
		return node, chain, nil
	}
	if !node.sharedEffective() {
		return DriveNode{}, nil, errDriveNotFound
	}
	start := len(chain) - 1
	for start > 0 && chain[start].SharedByParent {
		start--
	}
	return node, chain[start:], nil
}

// ownedDriveFolderLocked checks that parentID is "" (the user's root) or a folder the user owns.
func (a *App) ownedDriveFolderLocked(parentID string, user authUser) (DriveNode, error) {
	if parentID == "" {
		return DriveNode{}, nil
	}
	chain, err := a.driveChainLocked(parentID)
	if err != nil {
		return DriveNode{}, err
	}
	parent := chain[len(chain)-1]
	if parent.Owner != user.Username || parent.Kind != driveFolder || chainTrashed(chain) {
		return DriveNode{}, errDriveNotFound
	}
	return parent, nil
}

// checkDriveTargetLocked checks that target is a folder the user owns ("" is their root)
// and that it is not nodeID itself or below it, so nodeID can be moved or copied there.
func (a *App) checkDriveTargetLocked(nodeID, target string, user authUser, insideMessage string) error {
	if _, err := a.ownedDriveFolderLocked(target, user); err != nil {
		return err
	}
	if target == "" {
		return nil
	}
	chain, err := a.driveChainLocked(target)
	if err != nil {
		return err
	}
	for _, ancestor := range chain {
		if ancestor.ID == nodeID {
			return newBadItemRequest(insideMessage)
		}
	}
	return nil
}

func cleanDriveName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return "", newBadItemRequest("名称无效")
	}
	if len(name) > maxDriveNameBytes {
		return "", newBadItemRequest("名称过长")
	}
	return name, nil
}

func (a *App) driveNameTakenLocked(owner, parentID, name, exceptID string) (bool, error) {
	var count int
	err := a.db.QueryRow(`SELECT COUNT(*) FROM drive_nodes WHERE owner = ? AND parent_id = ? AND name = ? AND id != ? AND trashed_at = ''`, owner, parentID, name, exceptID).Scan(&count)
	return count > 0, err
}

// freeDriveNameLocked returns name, or "name (2).ext", "name (3).ext"… when it is taken.
func (a *App) freeDriveNameLocked(owner, parentID, name string) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	candidate := name
	for i := 2; ; i++ {
		taken, err := a.driveNameTakenLocked(owner, parentID, candidate, "")
		if err != nil || !taken {
			return candidate, err
		}
		candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
	}
}

func (a *App) insertDriveNodeLocked(ctx context.Context, tx *sql.Tx, n DriveNode) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_nodes (`+driveColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
		n.ID, n.Owner, n.ParentID, n.Kind, n.Name, n.Size, n.MimeType, n.StoredName, n.Visibility,
		n.CreatedAt.Format(time.RFC3339Nano), n.UpdatedAt.Format(time.RFC3339Nano), n.ContentHash)
	return err
}

func writeDriveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errDriveNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "文件或文件夹不存在"})
	case errors.Is(err, errDriveConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, errBadItemRequest):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		log.Printf("drive: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "操作失败"})
	}
}

func decodeDriveBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return false
	}
	return true
}

func (a *App) handleDrive(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	user, _ := a.authenticatedUser(r)
	path := strings.TrimPrefix(r.URL.Path, "/api/drive/")
	switch {
	case path == "list":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		a.listDrive(w, r, user)
	case path == "folders":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.createDriveFolder(w, r, user)
	case path == "folders/ensure":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.ensureDriveFolder(w, r, user)
	case path == "files":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.createDriveFile(w, r, user)
	case path == "backup":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		a.backupSummary(w, user)
	case path == "backup/check":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.checkBackup(w, r, user)
	case path == "backup/files":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.addBackupFile(w, r, user)
	case path == "batch":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.batchDrive(w, r, user)
	case path == "search":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		a.searchDrive(w, r, user)
	case path == "restore":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.restoreDriveNode(w, r, user)
	case path == "trash":
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, http.MethodDelete)
			return
		}
		a.emptyDriveTrash(w, user)
	case strings.HasPrefix(path, "zip/"):
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		a.zipDriveFolder(w, r, user, strings.TrimPrefix(path, "zip/"))
	case path == "links" || strings.HasPrefix(path, "links/"):
		a.handleDriveLinks(w, r, user, strings.TrimPrefix(strings.TrimPrefix(path, "links"), "/"))
	case path == "save":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.saveAttachmentToDrive(w, r, user)
	case strings.HasPrefix(path, "nodes/"):
		id := strings.TrimPrefix(path, "nodes/")
		switch r.Method {
		case http.MethodPatch:
			a.updateDriveNode(w, r, user, id)
		case http.MethodDelete:
			if r.URL.Query().Get("permanent") == "1" {
				a.purgeDriveNode(w, user, id)
			} else {
				a.trashDriveNode(w, user, id)
			}
		default:
			methodNotAllowed(w, http.MethodPatch, http.MethodDelete)
		}
	case strings.HasPrefix(path, "files/"), strings.HasPrefix(path, "previews/"):
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		a.serveDriveFile(w, r, user, strings.HasPrefix(path, "previews/"), path[strings.Index(path, "/")+1:])
	default:
		http.NotFound(w, r)
	}
}

func sortDriveNodes(nodes []DriveNode) {
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].Kind != nodes[j].Kind {
			return nodes[i].Kind == driveFolder
		}
		return strings.ToLower(nodes[i].Name) < strings.ToLower(nodes[j].Name)
	})
}

func (a *App) listDrive(w http.ResponseWriter, r *http.Request, user authUser) {
	folderID := strings.TrimSpace(r.URL.Query().Get("folder"))
	scope := r.URL.Query().Get("scope")
	if scope == "trash" && folderID == "" {
		a.listDriveTrash(w, user)
		return
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	listing := driveListing{Path: []DriveNode{}, Items: []DriveNode{}}
	var rows *sql.Rows
	var err error
	inheritShared := false
	switch {
	case folderID != "":
		folder, path, err := a.visibleDriveNodeLocked(folderID, user)
		if err == nil && folder.Kind != driveFolder {
			err = errDriveNotFound
		}
		if err != nil {
			writeDriveError(w, err)
			return
		}
		a.fillDriveURLs(&folder)
		listing.Folder, listing.Path = &folder, path
		inheritShared = folder.sharedEffective()
		rows, err = a.db.Query(`SELECT `+driveColumns+` FROM drive_nodes WHERE parent_id = ? AND trashed_at = ''`, folder.ID)
		if err != nil {
			writeDriveError(w, err)
			return
		}
	case scope == "shared":
		// Everyone's topmost shared nodes; whatever is inside them is reached by opening the folder.
		rows, err = a.db.Query(`SELECT ` + driveColumns + ` FROM drive_nodes WHERE visibility = 'shared' AND trashed_at = ''`)
		if err != nil {
			writeDriveError(w, err)
			return
		}
	default:
		rows, err = a.db.Query(`SELECT `+driveColumns+` FROM drive_nodes WHERE owner = ? AND parent_id = '' AND trashed_at = ''`, user.Username)
		if err != nil {
			writeDriveError(w, err)
			return
		}
	}
	for rows.Next() {
		n, err := scanDriveNode(rows)
		if err != nil {
			rows.Close()
			writeDriveError(w, err)
			return
		}
		n.SharedByParent = inheritShared
		listing.Items = append(listing.Items, n)
	}
	rows.Close()
	if folderID == "" && scope == "shared" {
		roots := listing.Items[:0]
		for _, n := range listing.Items {
			chain, err := a.driveChainLocked(n.ID)
			if err != nil || chainTrashed(chain) || chain[len(chain)-1].SharedByParent {
				continue
			}
			roots = append(roots, n)
		}
		listing.Items = roots
	}
	for i := range listing.Items {
		a.fillDriveURLs(&listing.Items[i])
	}
	if err := a.fillDriveFolderStatsLocked(listing.Items); err != nil {
		writeDriveError(w, err)
		return
	}
	if listing.Folder != nil {
		current := []DriveNode{*listing.Folder}
		if err := a.fillDriveFolderStatsLocked(current); err != nil {
			writeDriveError(w, err)
			return
		}
		listing.Folder = &current[0]
	}
	sortDriveNodes(listing.Items)
	writeJSON(w, http.StatusOK, listing)
}

func (a *App) createDriveFolder(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		ParentID string `json:"parentId"`
		Name     string `json:"name"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	name, err := cleanDriveName(body.Name)
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.mu.Lock()
	node, err := func() (DriveNode, error) {
		if _, err := a.ownedDriveFolderLocked(body.ParentID, user); err != nil {
			return DriveNode{}, err
		}
		if taken, err := a.driveNameTakenLocked(user.Username, body.ParentID, name, ""); err != nil || taken {
			if err == nil {
				err = errDriveConflict
			}
			return DriveNode{}, err
		}
		now := time.Now().UTC()
		n := DriveNode{ID: randomID(), Owner: user.Username, ParentID: body.ParentID, Kind: driveFolder, Name: name, Visibility: visibilityPrivate, CreatedAt: now, UpdatedAt: now}
		tx, err := a.db.Begin()
		if err != nil {
			return DriveNode{}, err
		}
		if err := a.insertDriveNodeLocked(r.Context(), tx, n); err != nil {
			_ = tx.Rollback()
			return DriveNode{}, err
		}
		return n, tx.Commit()
	}()
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.notifyDrive(user.Username, body.ParentID)
	writeJSON(w, http.StatusCreated, node)
}

// ensureDriveFolder walks path below parentId, reusing folders that already exist and
// creating the missing ones, and returns the last folder. Uploading a folder whose name is
// taken therefore merges into it; a file with one of the names is a conflict.
func (a *App) ensureDriveFolder(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		ParentID string `json:"parentId"`
		Path     string `json:"path"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	var names []string
	for _, segment := range strings.Split(body.Path, "/") {
		if strings.TrimSpace(segment) == "" {
			continue
		}
		name, err := cleanDriveName(segment)
		if err != nil {
			writeDriveError(w, err)
			return
		}
		names = append(names, name)
	}
	if len(names) == 0 || len(names) > maxDriveDepth {
		writeDriveError(w, newBadItemRequest("文件夹路径无效"))
		return
	}
	a.mu.Lock()
	folder, created, err := a.ensureDriveFolderLocked(r.Context(), user, body.ParentID, names)
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	if created {
		a.notifyDrive(user.Username, body.ParentID)
	}
	writeJSON(w, http.StatusOK, folder)
}

// ensureDriveFolderLocked does ensureDriveFolder's work: it returns the folder at names
// below parentID and whether any level had to be created.
func (a *App) ensureDriveFolderLocked(ctx context.Context, user authUser, parentID string, names []string) (DriveNode, bool, error) {
	if _, err := a.ownedDriveFolderLocked(parentID, user); err != nil {
		return DriveNode{}, false, err
	}
	var current DriveNode
	created := false
	for _, name := range names {
		existing, err := scanDriveNode(a.db.QueryRow(`SELECT `+driveColumns+` FROM drive_nodes WHERE owner = ? AND parent_id = ? AND name = ? AND trashed_at = ''`, user.Username, parentID, name))
		switch {
		case err == nil && existing.Kind == driveFolder:
			current = existing
		case err == nil:
			return DriveNode{}, false, fmt.Errorf("%w：“%s”", errDriveConflict, name)
		case errors.Is(err, sql.ErrNoRows):
			now := time.Now().UTC()
			current = DriveNode{ID: randomID(), Owner: user.Username, ParentID: parentID, Kind: driveFolder, Name: name, Visibility: visibilityPrivate, CreatedAt: now, UpdatedAt: now}
			tx, err := a.db.Begin()
			if err != nil {
				return DriveNode{}, false, err
			}
			if err := a.insertDriveNodeLocked(ctx, tx, current); err != nil {
				_ = tx.Rollback()
				return DriveNode{}, false, err
			}
			if err := tx.Commit(); err != nil {
				return DriveNode{}, false, err
			}
			created = true
		default:
			return DriveNode{}, false, err
		}
		parentID = current.ID
	}
	return current, created, nil
}

// addDriveFile records a file already placed at storedPath (inside driveDir) as a new node,
// deleting uploadID's row in the same transaction when it came from an upload.
func (a *App) addDriveFile(ctx context.Context, user authUser, parentID, fileName, declaredType, storedPath string, size int64, uploadID string) (DriveNode, error) {
	attachment, finalPath := finishAttachment("", storedPath, fileName, declaredType, size)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.insertDriveFileLocked(ctx, user, parentID, attachment, finalPath, uploadID, nil)
}

// backupRecord is what insertDriveFileLocked notes about a file that came from a photo backup.
type backupRecord struct {
	Hash    string
	Alias   string // second identity for videos, "" otherwise
	TakenOn string // "2026-12-25", or "" when the file does not say
}

// insertDriveFileLocked records the file at finalPath as a new node in parentID, together
// with its backup record if it has one. On failure the file is removed again.
func (a *App) insertDriveFileLocked(ctx context.Context, user authUser, parentID string, attachment Attachment, finalPath, uploadID string, backup *backupRecord) (DriveNode, error) {
	if _, err := a.ownedDriveFolderLocked(parentID, user); err != nil {
		_ = os.Remove(finalPath)
		return DriveNode{}, err
	}
	name, err := a.freeDriveNameLocked(user.Username, parentID, attachment.Name)
	if err != nil {
		_ = os.Remove(finalPath)
		return DriveNode{}, err
	}
	now := time.Now().UTC()
	n := DriveNode{
		ID: strings.TrimSuffix(attachment.StoredName, filepath.Ext(attachment.StoredName)), Owner: user.Username, ParentID: parentID,
		Kind: driveFile, Name: name, Size: attachment.Size, MimeType: attachment.MimeType, StoredName: attachment.StoredName,
		Visibility: visibilityPrivate, CreatedAt: now, UpdatedAt: now,
	}
	if !isUploadID(n.ID) {
		n.ID = randomID()
	}
	if backup != nil {
		n.ContentHash = backup.Hash
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		_ = os.Remove(finalPath)
		return DriveNode{}, err
	}
	if err := a.insertDriveNodeLocked(ctx, tx, n); err != nil {
		_ = tx.Rollback()
		_ = os.Remove(finalPath)
		return DriveNode{}, err
	}
	if backup != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_backups (owner, hash, alias, taken_on, created_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(owner, hash) DO NOTHING`, user.Username, backup.Hash, backup.Alias, backup.TakenOn, now.Format(time.RFC3339Nano)); err != nil {
			_ = tx.Rollback()
			_ = os.Remove(finalPath)
			return DriveNode{}, err
		}
	}
	if uploadID != "" {
		res, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, uploadID)
		if err == nil {
			if count, _ := res.RowsAffected(); count != 1 {
				err = newBadItemRequest("upload already used: " + uploadID)
			}
		}
		if err != nil {
			_ = tx.Rollback()
			_ = os.Remove(finalPath)
			return DriveNode{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		_ = os.Remove(finalPath)
		return DriveNode{}, err
	}
	a.fillDriveURLs(&n)
	return n, nil
}

func (a *App) createDriveFile(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		ParentID string `json:"parentId"`
		UploadID string `json:"uploadId"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	if err := os.MkdirAll(a.driveDir(), 0o700); err != nil {
		writeDriveError(w, err)
		return
	}
	record, storedPath, size, err := a.claimUpload(body.UploadID, user, a.driveDir())
	if err != nil {
		writeDriveError(w, err)
		return
	}
	node, err := a.addDriveFile(r.Context(), user, body.ParentID, record.Name, record.MimeType, storedPath, size, record.ID)
	if err != nil {
		writeDriveError(w, err)
		return
	}
	_ = os.Remove(a.uploadPartPath(record.ID))
	a.uploadLocks.forget(record.ID)
	a.notifyDrive(user.Username, body.ParentID)
	writeJSON(w, http.StatusCreated, node)
}

func (a *App) saveAttachmentToDrive(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		ParentID   string `json:"parentId"`
		ItemID     string `json:"itemId"`
		StoredName string `json:"storedName"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	attachment, srcPath, found := a.lookupAttachment(body.ItemID+"/"+body.StoredName, user)
	if !found {
		writeDriveError(w, errDriveNotFound)
		return
	}
	if err := os.MkdirAll(a.driveDir(), 0o700); err != nil {
		writeDriveError(w, err)
		return
	}
	target := filepath.Join(a.driveDir(), randomID()+filepath.Ext(attachment.StoredName))
	if err := os.Link(srcPath, target); err != nil {
		if err := copyFile(srcPath, target); err != nil {
			writeDriveError(w, err)
			return
		}
	}
	node, err := a.addDriveFile(r.Context(), user, body.ParentID, attachment.Name, attachment.MimeType, target, attachment.Size, "")
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.notifyDrive(user.Username, body.ParentID)
	writeJSON(w, http.StatusCreated, node)
}

func (a *App) updateDriveNode(w http.ResponseWriter, r *http.Request, user authUser, id string) {
	var body struct {
		Name       *string `json:"name"`
		ParentID   *string `json:"parentId"`
		Visibility *string `json:"visibility"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	a.mu.Lock()
	node, err := func() (DriveNode, error) {
		if !isUploadID(id) {
			return DriveNode{}, errDriveNotFound
		}
		chain, err := a.driveChainLocked(id)
		if err != nil || chainTrashed(chain) || chain[len(chain)-1].Owner != user.Username {
			return DriveNode{}, errDriveNotFound
		}
		node := chain[len(chain)-1]
		if body.Name != nil {
			if node.Name, err = cleanDriveName(*body.Name); err != nil {
				return DriveNode{}, err
			}
		}
		if body.ParentID != nil && *body.ParentID != node.ParentID {
			target := strings.TrimSpace(*body.ParentID)
			if err := a.checkDriveTargetLocked(node.ID, target, user, "不能移动到自身或其子文件夹中"); err != nil {
				return DriveNode{}, err
			}
			node.ParentID = target
		}
		if body.Visibility != nil {
			if node.Visibility, err = normalizeVisibility(*body.Visibility); err != nil {
				return DriveNode{}, err
			}
		}
		if taken, err := a.driveNameTakenLocked(node.Owner, node.ParentID, node.Name, node.ID); err != nil || taken {
			if err == nil {
				err = errDriveConflict
			}
			return DriveNode{}, err
		}
		node.UpdatedAt = time.Now().UTC()
		if _, err := a.db.Exec(`UPDATE drive_nodes SET name = ?, parent_id = ?, visibility = ?, updated_at = ? WHERE id = ?`,
			node.Name, node.ParentID, node.Visibility, node.UpdatedAt.Format(time.RFC3339Nano), node.ID); err != nil {
			return DriveNode{}, err
		}
		chain, err = a.driveChainLocked(node.ID)
		if err != nil {
			return DriveNode{}, err
		}
		return chain[len(chain)-1], nil
	}()
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.fillDriveURLs(&node)
	// Sharing changes and moves can change what others see anywhere, so tell everyone.
	a.events.publishDrive("")
	writeJSON(w, http.StatusOK, node)
}

func (a *App) serveDriveFile(w http.ResponseWriter, r *http.Request, user authUser, preview bool, id string) {
	a.mu.RLock()
	node, _, err := a.visibleDriveNodeLocked(id, user)
	a.mu.RUnlock()
	if err != nil || node.Kind != driveFile || node.StoredName == "" {
		http.NotFound(w, r)
		return
	}
	attachment := Attachment{Name: node.Name, StoredName: node.StoredName, Size: node.Size, MimeType: node.MimeType}
	path := filepath.Join(a.driveDir(), node.StoredName)
	if preview {
		if !isSafePreviewMimeType(node.MimeType) {
			attachment.Name, attachment.MimeType = jpegName(node.Name), "image/jpeg"
			path = a.drivePreviewPath(node.StoredName)
		}
		servePreview(w, r, attachment, path)
		return
	}
	serveAttachment(w, r, attachment, path)
}

// notifyDrive tells clients that a folder's contents changed. Changes inside a shared
// folder reach everyone; otherwise only the owner.
func (a *App) notifyDrive(owner, parentID string) {
	shared := false
	if parentID != "" {
		a.mu.RLock()
		if chain, err := a.driveChainLocked(parentID); err == nil {
			shared = chain[len(chain)-1].sharedEffective()
		}
		a.mu.RUnlock()
	}
	if shared {
		owner = ""
	}
	a.events.publishDrive(owner)
}
