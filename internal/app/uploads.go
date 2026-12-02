package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Resumable uploads: the browser sends a file in chunks to /api/uploads/{id} and then
// references the finished upload by id when creating the item. If the connection drops,
// the client asks for the current offset (GET) and continues from there.
//
//	POST   /api/uploads        {"name","size","mimeType"} → 201 upload status
//	GET    /api/uploads/{id}   → upload status (offset = bytes received so far)
//	PUT    /api/uploads/{id}   header Upload-Offset: N, body = bytes [N, N+len) → upload status
//	DELETE /api/uploads/{id}   abandon the upload
//
// Partial data lives in DATA_DIR/uploads (outside files/, so backups skip it) and is
// removed once the item is created or after uploadExpiry without progress.

const (
	uploadExpiry          = 24 * time.Hour
	uploadChunkReadWindow = 2 * time.Minute
	// A finished upload waits until the item that references it is sent, so one item with
	// many files keeps that many uploads open. Only uploads still receiving bytes are
	// tightly capped; the total just keeps a forgotten pile from growing without bound.
	maxItemUploads       = 100
	maxIncompleteUploads = 20
	maxPendingUploads    = 150
	// When the in-progress cap is reached, an upload with no progress for this long is
	// given up to make room (e.g. a send abandoned after the connection dropped).
	uploadIdleReclaim = 10 * time.Minute
	maxUploadNameBytes   = 255
	// Resumable uploads stream to disk chunk by chunk, so they allow far larger files than
	// a single multipart request (maxAttachmentBytes).
	maxUploadBytes = 2 << 30
)

var (
	errUploadNotFound = errors.New("upload not found")
	errUploadTooLarge = errors.New("file exceeds 2GB limit")
)

type uploadStatus struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	MimeType string `json:"mimeType"`
	Offset   int64  `json:"offset"`
	Complete bool   `json:"complete"`
}

type uploadRecord struct {
	ID       string
	Username string
	Name     string
	Size     int64
	MimeType string
}

// uploadLocks serializes chunk writes per upload id.
type uploadLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (l *uploadLocks) get(id string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = map[string]*sync.Mutex{}
	}
	m, ok := l.locks[id]
	if !ok {
		m = &sync.Mutex{}
		l.locks[id] = m
	}
	return m
}

func (l *uploadLocks) forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.locks, id)
}

func (a *App) uploadsDir() string {
	return filepath.Join(a.cfg.DataDir, "uploads")
}

func (a *App) uploadPartPath(id string) string {
	return filepath.Join(a.uploadsDir(), id+".part")
}

func isUploadID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (a *App) handleUploads(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	user, _ := a.authenticatedUser(r)
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/uploads"), "/")
	if id == "" {
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		a.startUpload(w, r, user)
		return
	}
	record, err := a.lookupUpload(id, user)
	if err != nil {
		if errors.Is(err, errUploadNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load upload failed"})
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		status, err := a.uploadStatusOf(record)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "read upload failed"})
			return
		}
		writeJSON(w, http.StatusOK, status)
	case http.MethodPut, http.MethodPatch:
		a.appendUploadChunk(w, r, record)
	case http.MethodDelete:
		lock := a.uploadLocks.get(record.ID)
		lock.Lock()
		err := a.removeUpload(record.ID)
		lock.Unlock()
		a.uploadLocks.forget(record.ID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete upload failed"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

func (a *App) startUpload(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		Name     string `json:"name"`
		Size     int64  `json:"size"`
		MimeType string `json:"mimeType"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	name := strings.TrimSpace(filepath.Base(strings.ReplaceAll(body.Name, "\\", "/")))
	if name == "" || name == "." || name == "/" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file name is required"})
		return
	}
	if len(name) > maxUploadNameBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file name is too long"})
		return
	}
	if body.Size < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid size"})
		return
	}
	if body.Size > maxUploadBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": errUploadTooLarge.Error()})
		return
	}
	a.expireStaleUploads()
	pending, incomplete, err := a.countUploads(user.Username)
	if err == nil && incomplete >= maxIncompleteUploads && a.reclaimIdleUpload(user.Username) {
		pending, incomplete, err = a.countUploads(user.Username)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "start upload failed"})
		return
	}
	if incomplete >= maxIncompleteUploads || pending >= maxPendingUploads {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many unfinished uploads; send or remove some first", "pending": pending, "limit": maxPendingUploads})
		return
	}
	if err := os.MkdirAll(a.uploadsDir(), 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "start upload failed"})
		return
	}
	record := uploadRecord{ID: randomID(), Username: user.Username, Name: name, Size: body.Size, MimeType: strings.TrimSpace(body.MimeType)}
	part, err := os.OpenFile(a.uploadPartPath(record.ID), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "start upload failed"})
		return
	}
	_ = part.Close()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	a.mu.Lock()
	_, err = a.db.Exec(`INSERT INTO uploads (id, username, name, size, mime_type, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.Username, record.Name, record.Size, record.MimeType, now, now)
	a.mu.Unlock()
	if err != nil {
		_ = os.Remove(a.uploadPartPath(record.ID))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "start upload failed"})
		return
	}
	writeJSON(w, http.StatusCreated, uploadStatus{ID: record.ID, Name: record.Name, Size: record.Size, MimeType: record.MimeType, Complete: record.Size == 0})
}

func (a *App) appendUploadChunk(w http.ResponseWriter, r *http.Request, record uploadRecord) {
	offset, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("Upload-Offset")), 10, 64)
	if err != nil || offset < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Upload-Offset header is required"})
		return
	}
	lock := a.uploadLocks.get(record.ID)
	lock.Lock()
	defer lock.Unlock()

	path := a.uploadPartPath(record.ID)
	part, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "open upload failed"})
		return
	}
	defer part.Close()
	info, err := part.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "read upload failed"})
		return
	}
	current := info.Size()
	if offset != current {
		// The client's view is stale (e.g. a chunk landed but the response was lost): tell it where to resume.
		writeJSON(w, http.StatusConflict, map[string]any{"error": "offset mismatch", "offset": current})
		return
	}
	// A stalled client must not hold the upload lock forever.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadChunkReadWindow))
	remaining := record.Size - current
	written, copyErr := io.Copy(part, io.LimitReader(r.Body, remaining))
	if copyErr == nil && written == remaining {
		// Anything beyond the declared size is an error; the stored bytes stay valid.
		if n, _ := r.Body.Read(make([]byte, 1)); n > 0 {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "chunk exceeds declared file size"})
			return
		}
	}
	a.mu.Lock()
	_, _ = a.db.Exec(`UPDATE uploads SET updated_at = ? WHERE id = ?`, time.Now().UTC().Format(time.RFC3339Nano), record.ID)
	a.mu.Unlock()
	if copyErr != nil {
		// Whatever arrived before the connection broke is kept; the client resumes from the new offset.
		log.Printf("upload %s interrupted at %d/%d: %v", record.ID, current+written, record.Size, copyErr)
		return
	}
	offsetNow := current + written
	writeJSON(w, http.StatusOK, uploadStatus{ID: record.ID, Name: record.Name, Size: record.Size, MimeType: record.MimeType, Offset: offsetNow, Complete: offsetNow == record.Size})
}

func (a *App) lookupUpload(id string, user authUser) (uploadRecord, error) {
	if !isUploadID(id) {
		return uploadRecord{}, errUploadNotFound
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	var record uploadRecord
	err := a.db.QueryRow(`SELECT id, username, name, size, mime_type FROM uploads WHERE id = ?`, id).Scan(&record.ID, &record.Username, &record.Name, &record.Size, &record.MimeType)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && record.Username != user.Username) {
		return uploadRecord{}, errUploadNotFound
	}
	if err != nil {
		return uploadRecord{}, err
	}
	return record, nil
}

func (a *App) uploadStatusOf(record uploadRecord) (uploadStatus, error) {
	info, err := os.Stat(a.uploadPartPath(record.ID))
	if err != nil {
		return uploadStatus{}, err
	}
	return uploadStatus{ID: record.ID, Name: record.Name, Size: record.Size, MimeType: record.MimeType, Offset: info.Size(), Complete: info.Size() == record.Size}, nil
}

// countUploads returns how many uploads the user has not attached to an item yet, and
// how many of those are still missing bytes.
func (a *App) countUploads(username string) (pending, incomplete int, err error) {
	a.mu.RLock()
	rows, err := a.db.Query(`SELECT id, size FROM uploads WHERE username = ?`, username)
	if err != nil {
		a.mu.RUnlock()
		return 0, 0, err
	}
	type row struct {
		id   string
		size int64
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.size); err != nil {
			rows.Close()
			a.mu.RUnlock()
			return 0, 0, err
		}
		list = append(list, r)
	}
	err = rows.Err()
	rows.Close()
	a.mu.RUnlock()
	if err != nil {
		return 0, 0, err
	}
	for _, r := range list {
		pending++
		if info, err := os.Stat(a.uploadPartPath(r.id)); err != nil || info.Size() < r.size {
			incomplete++
		}
	}
	return pending, incomplete, nil
}

// reclaimIdleUpload removes the user's longest-idle unfinished upload if it has made no
// progress for uploadIdleReclaim, and reports whether it removed one.
func (a *App) reclaimIdleUpload(username string) bool {
	cutoff := time.Now().UTC().Add(-uploadIdleReclaim).Format(time.RFC3339Nano)
	a.mu.RLock()
	rows, err := a.db.Query(`SELECT id, size FROM uploads WHERE username = ? AND updated_at < ? ORDER BY updated_at`, username, cutoff)
	if err != nil {
		a.mu.RUnlock()
		return false
	}
	var victim string
	for rows.Next() {
		var id string
		var size int64
		if rows.Scan(&id, &size) != nil {
			continue
		}
		if info, err := os.Stat(a.uploadPartPath(id)); err != nil || info.Size() < size {
			victim = id
			break
		}
	}
	rows.Close()
	a.mu.RUnlock()
	if victim == "" {
		return false
	}
	lock := a.uploadLocks.get(victim)
	lock.Lock()
	err = a.removeUpload(victim)
	lock.Unlock()
	a.uploadLocks.forget(victim)
	if err != nil {
		log.Printf("reclaim idle upload %s: %v", victim, err)
		return false
	}
	log.Printf("reclaimed idle upload %s of %s to make room", victim, username)
	return true
}

func (a *App) removeUpload(id string) error {
	a.mu.Lock()
	_, err := a.db.Exec(`DELETE FROM uploads WHERE id = ?`, id)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.Remove(a.uploadPartPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// expireStaleUploads drops uploads that have made no progress for uploadExpiry.
func (a *App) expireStaleUploads() {
	cutoff := time.Now().UTC().Add(-uploadExpiry).Format(time.RFC3339Nano)
	a.mu.RLock()
	rows, err := a.db.Query(`SELECT id FROM uploads WHERE updated_at < ?`, cutoff)
	if err != nil {
		a.mu.RUnlock()
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	a.mu.RUnlock()
	for _, id := range ids {
		if err := a.removeUpload(id); err != nil {
			log.Printf("expire upload %s: %v", id, err)
		}
	}
}

// claimUpload moves a finished upload into itemDir and returns the source for an attachment.
// The upload row is deleted later, inside the item's transaction.
func (a *App) claimUpload(id string, user authUser, itemDir string) (uploadRecord, string, int64, error) {
	record, err := a.lookupUpload(strings.TrimSpace(id), user)
	if err != nil {
		if errors.Is(err, errUploadNotFound) {
			return uploadRecord{}, "", 0, newBadItemRequest("upload not found: " + id)
		}
		return uploadRecord{}, "", 0, err
	}
	lock := a.uploadLocks.get(record.ID)
	lock.Lock()
	defer lock.Unlock()
	status, err := a.uploadStatusOf(record)
	if err != nil {
		return uploadRecord{}, "", 0, fmt.Errorf("read upload: %w", err)
	}
	if !status.Complete {
		return uploadRecord{}, "", 0, newBadItemRequest(fmt.Sprintf("upload %s is incomplete (%d of %d bytes)", id, status.Offset, status.Size))
	}
	target := filepath.Join(itemDir, randomID()+filepath.Ext(record.Name))
	// Hard-link rather than rename so a failed item creation leaves the upload intact for a retry.
	if err := os.Link(a.uploadPartPath(record.ID), target); err != nil {
		if err := copyFile(a.uploadPartPath(record.ID), target); err != nil {
			return uploadRecord{}, "", 0, fmt.Errorf("claim upload: %w", err)
		}
	}
	return record, target, status.Size, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
