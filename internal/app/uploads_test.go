package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func uploadDo(t *testing.T, client *http.Client, method, rawURL string, offset int64, contentType string, body io.Reader) (int, uploadStatus, string) {
	t.Helper()
	req, _ := http.NewRequest(method, rawURL, body)
	req.Header.Set("Origin", "http://127.0.0.1:9999")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if offset >= 0 {
		req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var status uploadStatus
	_ = json.Unmarshal(raw, &status)
	return resp.StatusCode, status, string(raw)
}

func startTestUpload(t *testing.T, client *http.Client, baseURL, name string, size int) uploadStatus {
	t.Helper()
	body := `{"name":` + strconv.Quote(name) + `,"size":` + strconv.Itoa(size) + `,"mimeType":"application/octet-stream"}`
	code, status, raw := uploadDo(t, client, http.MethodPost, baseURL+"/api/uploads", -1, "application/json", strings.NewReader(body))
	if code != http.StatusCreated || status.ID == "" {
		t.Fatalf("start upload status=%d body=%s", code, raw)
	}
	return status
}

func TestResumableUploadAcrossInterruptedChunks(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	content := bytes.Repeat([]byte("0123456789abcdef"), 1000) // 16000 bytes
	up := startTestUpload(t, client, server.URL, "notes.txt", len(content))
	uploadURL := server.URL + "/api/uploads/" + up.ID

	// First chunk lands.
	code, status, raw := uploadDo(t, client, http.MethodPut, uploadURL, 0, "application/offset+octet-stream", bytes.NewReader(content[:6000]))
	if code != http.StatusOK || status.Offset != 6000 || status.Complete {
		t.Fatalf("chunk 1 status=%d body=%s", code, raw)
	}
	// A retried chunk with a stale offset is rejected and told where to resume.
	code, status, _ = uploadDo(t, client, http.MethodPut, uploadURL, 0, "", bytes.NewReader(content[:6000]))
	if code != http.StatusConflict || status.Offset != 6000 {
		t.Fatalf("stale chunk status=%d offset=%d, want 409 at 6000", code, status.Offset)
	}
	// The client asks where to resume, then finishes.
	code, status, _ = uploadDo(t, client, http.MethodGet, uploadURL, -1, "", nil)
	if code != http.StatusOK || status.Offset != 6000 || status.Name != "notes.txt" {
		t.Fatalf("status check=%d %+v", code, status)
	}
	code, status, raw = uploadDo(t, client, http.MethodPut, uploadURL, 6000, "", bytes.NewReader(content[6000:]))
	if code != http.StatusOK || !status.Complete {
		t.Fatalf("chunk 2 status=%d body=%s", code, raw)
	}
	// Bytes past the declared size are refused.
	code, _, _ = uploadDo(t, client, http.MethodPut, uploadURL, int64(len(content)), "", strings.NewReader("x"))
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("overflow chunk status=%d, want 413", code)
	}

	code, _, raw = uploadDo(t, client, http.MethodPost, server.URL+"/api/items", -1, "application/json", strings.NewReader(`{"message":"big","uploads":["`+up.ID+`"]}`))
	if code != http.StatusCreated {
		t.Fatalf("create item status=%d body=%s", code, raw)
	}
	var item Item
	_ = json.Unmarshal([]byte(raw), &item)
	if len(item.Attachments) != 1 || item.Attachments[0].Name != "notes.txt" || item.Attachments[0].Size != int64(len(content)) || item.Attachments[0].MimeType != "text/plain" {
		t.Fatalf("attachments = %+v", item.Attachments)
	}
	stored, err := os.ReadFile(filepath.Join(dataDir, "files", item.ID, item.Attachments[0].StoredName))
	if err != nil || !bytes.Equal(stored, content) {
		t.Fatalf("stored file mismatch (err=%v, len=%d)", err, len(stored))
	}
	// The upload is consumed: its partial file is gone and it cannot be reused.
	if _, err := os.Stat(filepath.Join(dataDir, "uploads", up.ID+".part")); !os.IsNotExist(err) {
		t.Fatalf("part file still present: %v", err)
	}
	code, _, _ = uploadDo(t, client, http.MethodPost, server.URL+"/api/items", -1, "application/json", strings.NewReader(`{"uploads":["`+up.ID+`"]}`))
	if code != http.StatusBadRequest {
		t.Fatalf("reusing upload status=%d, want 400", code)
	}
}

func TestIncompleteUploadCannotBeAttached(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	up := startTestUpload(t, client, server.URL, "half.bin", 100)
	uploadDo(t, client, http.MethodPut, server.URL+"/api/uploads/"+up.ID, 0, "", bytes.NewReader(make([]byte, 40)))

	code, _, raw := uploadDo(t, client, http.MethodPost, server.URL+"/api/items", -1, "application/json", strings.NewReader(`{"uploads":["`+up.ID+`"]}`))
	if code != http.StatusBadRequest || !strings.Contains(raw, "incomplete") {
		t.Fatalf("incomplete attach status=%d body=%s", code, raw)
	}
	// The failed item left the upload resumable.
	code, status, _ := uploadDo(t, client, http.MethodGet, server.URL+"/api/uploads/"+up.ID, -1, "", nil)
	if code != http.StatusOK || status.Offset != 40 {
		t.Fatalf("after failed attach status=%d %+v", code, status)
	}
	code, _, _ = uploadDo(t, client, http.MethodDelete, server.URL+"/api/uploads/"+up.ID, -1, "", nil)
	if code != http.StatusNoContent {
		t.Fatalf("delete upload status=%d", code)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "uploads", up.ID+".part")); !os.IsNotExist(err) {
		t.Fatalf("part file still present after delete: %v", err)
	}
}

func TestUploadsArePrivateToTheirOwnerAndSizeLimited(t *testing.T) {
	_, server, _ := newTestServer(t)
	admin := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, admin, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	up := startTestUpload(t, admin, server.URL, "secret.bin", 10)
	if code, _, _ := uploadDo(t, alice, http.MethodGet, server.URL+"/api/uploads/"+up.ID, -1, "", nil); code != http.StatusNotFound {
		t.Fatalf("other user status=%d, want 404", code)
	}
	if code, _, _ := uploadDo(t, alice, http.MethodPut, server.URL+"/api/uploads/"+up.ID, 0, "", strings.NewReader("x")); code != http.StatusNotFound {
		t.Fatalf("other user write status=%d, want 404", code)
	}
	code, _, raw := uploadDo(t, alice, http.MethodPost, server.URL+"/api/items", -1, "application/json", strings.NewReader(`{"uploads":["`+up.ID+`"]}`))
	if code != http.StatusBadRequest {
		t.Fatalf("other user attach status=%d body=%s", code, raw)
	}

	body := `{"name":"huge.bin","size":` + strconv.Itoa(maxUploadBytes+1) + `}`
	if code, _, _ := uploadDo(t, admin, http.MethodPost, server.URL+"/api/uploads", -1, "application/json", strings.NewReader(body)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status=%d, want 413", code)
	}
	if code, _, _ := uploadDo(t, admin, http.MethodPut, server.URL+"/api/uploads/"+up.ID, -1, "", strings.NewReader("x")); code != http.StatusBadRequest {
		t.Fatalf("missing offset status=%d, want 400", code)
	}
}

// One item can carry more files than the cap on uploads still in progress: finished
// uploads waiting to be sent don't count against it.
func TestManyFinishedUploadsInOneItem(t *testing.T) {
	_, server, _ := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	n := maxIncompleteUploads + 5
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		up := startTestUpload(t, client, server.URL, "photo"+strconv.Itoa(i)+".txt", 3)
		if code, _, raw := uploadDo(t, client, http.MethodPut, server.URL+"/api/uploads/"+up.ID, 0, "", strings.NewReader("abc")); code != http.StatusOK {
			t.Fatalf("upload %d status=%d body=%s", i, code, raw)
		}
		ids = append(ids, strconv.Quote(up.ID))
	}
	code, _, raw := uploadDo(t, client, http.MethodPost, server.URL+"/api/items", -1, "application/json", strings.NewReader(`{"uploads":[`+strings.Join(ids, ",")+`]}`))
	if code != http.StatusCreated {
		t.Fatalf("create item with %d files status=%d body=%s", n, code, raw)
	}
	var item Item
	_ = json.Unmarshal([]byte(raw), &item)
	if len(item.Attachments) != n {
		t.Fatalf("attachments = %d, want %d", len(item.Attachments), n)
	}
}

func TestUploadsStillReceivingAreCapped(t *testing.T) {
	_, server, _ := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	for i := 0; i < maxIncompleteUploads; i++ {
		startTestUpload(t, client, server.URL, "part"+strconv.Itoa(i)+".bin", 10)
	}
	body := `{"name":"one-more.bin","size":10}`
	code, _, raw := uploadDo(t, client, http.MethodPost, server.URL+"/api/uploads", -1, "application/json", strings.NewReader(body))
	if code != http.StatusTooManyRequests || !strings.Contains(raw, "too many unfinished uploads") {
		t.Fatalf("upload past the in-progress cap status=%d body=%s", code, raw)
	}
}

func TestItemFileCap(t *testing.T) {
	_, server, _ := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	ids := make([]string, maxItemUploads+1)
	for i := range ids {
		ids[i] = strconv.Quote(strings.Repeat("a", 32))
	}
	code, _, raw := uploadDo(t, client, http.MethodPost, server.URL+"/api/items", -1, "application/json", strings.NewReader(`{"uploads":[`+strings.Join(ids, ",")+`]}`))
	if code != http.StatusBadRequest || !strings.Contains(raw, "too many files") {
		t.Fatalf("item over the file cap status=%d body=%s", code, raw)
	}
}

// An upload abandoned long ago gives way to a new one instead of blocking uploads for a day.
func TestIdleUploadIsReclaimedWhenCapIsReached(t *testing.T) {
	application, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	var first uploadStatus
	for i := 0; i < maxIncompleteUploads; i++ {
		up := startTestUpload(t, client, server.URL, "part"+strconv.Itoa(i)+".bin", 10)
		if i == 0 {
			first = up
		}
	}
	old := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := application.db.Exec(`UPDATE uploads SET updated_at = ? WHERE id = ?`, old, first.ID); err != nil {
		t.Fatal(err)
	}
	startTestUpload(t, client, server.URL, "new.bin", 10)
	if code, _, _ := uploadDo(t, client, http.MethodGet, server.URL+"/api/uploads/"+first.ID, -1, "", nil); code != http.StatusNotFound {
		t.Fatalf("idle upload still there: status=%d", code)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "uploads", first.ID+".part")); !os.IsNotExist(err) {
		t.Fatalf("idle upload's part file still present: %v", err)
	}
}
