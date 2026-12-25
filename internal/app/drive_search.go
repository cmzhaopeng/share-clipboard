package app

import (
	"archive/zip"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxDriveSearchResults = 100
	maxDriveSearchQuery   = 100
	// Candidates fetched before access filtering; shared search may discard many of them.
	driveSearchScanLimit = 2000
)

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// searchDrive finds names containing q across the whole drive: the user's own files
// (scope=mine) or everything shared with everyone (scope=shared). Results carry their
// folder path in Location.
func (a *App) searchDrive(w http.ResponseWriter, r *http.Request, user authUser) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || utf8.RuneCountInString(q) > maxDriveSearchQuery {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请输入 1-100 个字符的搜索词"})
		return
	}
	shared := r.URL.Query().Get("scope") == "shared"
	pattern := "%" + escapeLike(q) + "%"
	a.mu.RLock()
	defer a.mu.RUnlock()
	var query string
	args := []any{pattern}
	if shared {
		query = `SELECT ` + driveColumns + ` FROM drive_nodes WHERE trashed_at = '' AND name LIKE ? ESCAPE '\' ORDER BY updated_at DESC LIMIT ?`
	} else {
		query = `SELECT ` + driveColumns + ` FROM drive_nodes WHERE owner = ? AND trashed_at = '' AND name LIKE ? ESCAPE '\' ORDER BY updated_at DESC LIMIT ?`
		args = []any{user.Username, pattern}
	}
	args = append(args, driveSearchScanLimit)
	rows, err := a.db.Query(query, args...)
	if err != nil {
		writeDriveError(w, err)
		return
	}
	var candidates []DriveNode
	for rows.Next() {
		n, err := scanDriveNode(rows)
		if err != nil {
			rows.Close()
			writeDriveError(w, err)
			return
		}
		candidates = append(candidates, n)
	}
	rows.Close()
	results := []DriveNode{}
	for _, candidate := range candidates {
		if len(results) >= maxDriveSearchResults {
			break
		}
		// Re-check through the ancestor chain: trashed folders hide their contents, and
		// shared results must actually be visible (shared themselves or via a folder).
		node, path, err := a.visibleDriveNodeLocked(candidate.ID, user)
		if err != nil || (shared && !node.sharedEffective()) {
			continue
		}
		node.Location = chainLocation(path[:len(path)-1])
		a.fillDriveURLs(&node)
		results = append(results, node)
	}
	if err := a.fillDriveFolderStatsLocked(results); err != nil {
		writeDriveError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, driveListing{Path: []DriveNode{}, Items: results})
}

type zipEntry struct {
	kind, path, storedName, mimeType, updatedAt string
}

// zipDriveFolder streams a folder and everything in it (skipping the recycle bin) as a zip.
// Already-compressed formats are stored as-is so large media zips cost no CPU.
func (a *App) zipDriveFolder(w http.ResponseWriter, r *http.Request, user authUser, id string) {
	a.mu.RLock()
	folder, _, err := a.visibleDriveNodeLocked(id, user)
	if err == nil && folder.Kind != driveFolder {
		err = errDriveNotFound
	}
	var entries []zipEntry
	if err == nil {
		entries, err = a.zipEntriesLocked(folder.ID)
	}
	a.mu.RUnlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.writeDriveZip(w, folder.Name, entries)
}

// writeDriveZip sends entries (from zipEntriesLocked) as name.zip.
func (a *App) writeDriveZip(w http.ResponseWriter, name string, entries []zipEntry) {
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", name+".zip"))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	zw := zip.NewWriter(w)
	for _, e := range entries {
		modified, _ := time.Parse(time.RFC3339Nano, e.updatedAt)
		header := &zip.FileHeader{Name: e.path, Modified: modified}
		if e.kind == driveFolder {
			header.Name += "/"
			if _, err := zw.CreateHeader(header); err != nil {
				return
			}
			continue
		}
		header.Method = zip.Deflate
		if alreadyCompressed(e.mimeType, e.path) {
			header.Method = zip.Store
		}
		f, err := os.Open(filepath.Join(a.driveDir(), e.storedName))
		if err != nil {
			// Deleted while zipping: leave it out rather than break the archive.
			log.Printf("drive zip: skip %s: %v", e.path, err)
			continue
		}
		out, err := zw.CreateHeader(header)
		if err == nil {
			_, err = io.Copy(out, f)
		}
		f.Close()
		if err != nil {
			// The client went away; the response is already partly sent.
			return
		}
	}
	_ = zw.Close()
}

func (a *App) zipEntriesLocked(folderID string) ([]zipEntry, error) {
	rows, err := a.db.Query(`WITH RECURSIVE tree(id, kind, path, stored_name, mime_type, updated_at) AS (
			SELECT id, kind, name, stored_name, mime_type, updated_at FROM drive_nodes WHERE id = ?
			UNION ALL
			SELECT d.id, d.kind, t.path || '/' || d.name, d.stored_name, d.mime_type, d.updated_at
			FROM drive_nodes d JOIN tree t ON d.parent_id = t.id
			WHERE d.trashed_at = '' AND t.kind = 'folder'
		) SELECT kind, path, stored_name, mime_type, updated_at FROM tree ORDER BY path`, folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []zipEntry
	for rows.Next() {
		var e zipEntry
		if err := rows.Scan(&e.kind, &e.path, &e.storedName, &e.mimeType, &e.updatedAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func alreadyCompressed(mimeType, name string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	if base != "image/svg+xml" && (strings.HasPrefix(base, "image/") || strings.HasPrefix(base, "video/") || strings.HasPrefix(base, "audio/")) {
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar", ".zst",
		".docx", ".xlsx", ".pptx", ".odt", ".ods", ".odp", ".epub", ".apk", ".jar",
		".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".mp4", ".mov", ".mkv", ".mp3", ".m4a", ".aac":
		return true
	}
	return false
}
