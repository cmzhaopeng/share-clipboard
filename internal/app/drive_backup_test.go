package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

var testJPEG = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00 preview")

// testContentHash hashes content the way the web UI does (web/src/backup.ts).
func testContentHash(content []byte) string {
	var digests []byte
	for piece := range slices.Chunk(content, 4*1024*1024) {
		sum := sha256.Sum256(piece)
		digests = append(digests, sum[:]...)
	}
	total := sha256.Sum256(digests)
	return hex.EncodeToString(total[:])
}

// finishBackup sends the request that turns a finished upload into a backed-up file.
func finishBackup(t *testing.T, client *http.Client, baseURL string, fields map[string]string, preview []byte) (int, DriveNode, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for name, value := range fields {
		_ = form.WriteField(name, value)
	}
	if preview != nil {
		part, _ := form.CreateFormFile("preview", "preview.jpg")
		_, _ = part.Write(preview)
	}
	_ = form.Close()
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/drive/backup/files", &body)
	req.Header.Set("Origin", "http://127.0.0.1:9999")
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("finish backup: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var answer struct {
		Node DriveNode `json:"node"`
	}
	_ = json.Unmarshal(raw, &answer)
	return resp.StatusCode, answer.Node, string(raw)
}

func uploadBytes(t *testing.T, client *http.Client, baseURL, name string, content []byte) string {
	t.Helper()
	up := startTestUpload(t, client, baseURL, name, len(content))
	if code, _, raw := uploadDo(t, client, http.MethodPut, baseURL+"/api/uploads/"+up.ID, 0, "", bytes.NewReader(content)); code != http.StatusOK {
		t.Fatalf("upload status=%d body=%s", code, raw)
	}
	return up.ID
}

// backUp sends one file through a photo backup and expects it to be stored.
func backUp(t *testing.T, client *http.Client, baseURL, name string, content []byte, alias string, preview []byte) DriveNode {
	t.Helper()
	code, node, raw := finishBackup(t, client, baseURL, map[string]string{
		"uploadId": uploadBytes(t, client, baseURL, name, content), "hash": testContentHash(content), "alias": alias,
		"month": "2026-12", "takenOn": "2026-12-25",
	}, preview)
	if code != http.StatusCreated {
		t.Fatalf("back up %s status=%d body=%s", name, code, raw)
	}
	return node
}

type backupAnswer struct {
	Known   []string `json:"known"`
	Removed []string `json:"removed"`
}

func checkBackupOf(t *testing.T, client *http.Client, baseURL string, files ...backupCandidate) backupAnswer {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"files": files})
	code, raw := driveDo(t, client, http.MethodPost, baseURL+"/api/drive/backup/check", string(body))
	if code != http.StatusOK {
		t.Fatalf("check status=%d body=%s", code, raw)
	}
	var answer backupAnswer
	_ = json.Unmarshal([]byte(raw), &answer)
	return answer
}

func candidate(content []byte) backupCandidate {
	return backupCandidate{Hash: testContentHash(content), Size: int64(len(content))}
}

func storedDriveFiles(t *testing.T, dataDir string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, "files", "drive"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(entries)
}

func TestBackupSendsEachFileOnce(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	photo := []byte("\xff\xd8\xff photo")
	video := bytes.Repeat([]byte("0123456789"), 420_000) // just over one 4 MiB piece
	other := []byte("not sent yet")

	if got := checkBackupOf(t, client, server.URL, candidate(photo), candidate(video)); len(got.Known)+len(got.Removed) != 0 {
		t.Fatalf("before the first backup = %+v", got)
	}
	sentPhoto := backUp(t, client, server.URL, "IMG_0001.JPG", photo, "", nil)
	sentVideo := backUp(t, client, server.URL, "IMG_0002.MOV", video, "", nil)

	root := driveList(t, client, server.URL, "scope=mine")
	if len(root.Items) != 1 || root.Items[0].Name != "相册备份" || *root.Items[0].FileCount != 2 {
		t.Fatalf("root = %+v", root.Items)
	}
	months := driveList(t, client, server.URL, "folder="+root.Items[0].ID)
	if len(months.Items) != 1 || months.Items[0].Name != "2026-12" || months.Items[0].ID != sentPhoto.ParentID {
		t.Fatalf("months = %+v", months.Items)
	}
	if code, body := driveDo(t, client, http.MethodGet, server.URL+sentVideo.URL, ""); code != http.StatusOK || body != string(video) {
		t.Fatalf("stored video differs (status=%d, %d bytes)", code, len(body))
	}

	// Renaming and moving a photo in the drive does not make it new again.
	code, raw := driveDo(t, client, http.MethodPatch, server.URL+"/api/drive/nodes/"+sentPhoto.ID, `{"name":"海边.jpg","parentId":""}`)
	mustDriveNode(t, code, raw, http.StatusOK)
	got := checkBackupOf(t, client, server.URL, candidate(photo), candidate(other), candidate(video))
	if !slices.Equal(got.Known, []string{testContentHash(photo), testContentHash(video)}) || len(got.Removed) != 0 {
		t.Fatalf("second backup = %+v", got)
	}

	// Two devices may send the same photo at once: the second copy is not kept.
	uploadID := uploadBytes(t, client, server.URL, "same.jpg", photo)
	code, node, raw := finishBackup(t, client, server.URL, map[string]string{"uploadId": uploadID, "hash": testContentHash(photo), "month": "2026-12"}, nil)
	if code != http.StatusOK || node.ID != sentPhoto.ID {
		t.Fatalf("sending it again status=%d body=%s", code, raw)
	}
	if n := storedDriveFiles(t, dataDir); n != 2 {
		t.Fatalf("%d files on disk, want 2", n)
	}
	if code, _, _ := uploadDo(t, client, http.MethodGet, server.URL+"/api/uploads/"+uploadID, -1, "", nil); code != http.StatusNotFound {
		t.Fatalf("duplicate upload still pending, status=%d", code)
	}

	code, raw = driveDo(t, client, http.MethodGet, server.URL+"/api/drive/backup", "")
	var summary struct {
		Count  int    `json:"count"`
		Latest string `json:"latest"`
	}
	_ = json.Unmarshal([]byte(raw), &summary)
	if code != http.StatusOK || summary.Count != 2 || summary.Latest != "2026-12-25" {
		t.Fatalf("summary status=%d body=%s", code, raw)
	}

	// Still known after a restart, which runs the schema changes again.
	reopened, err := New(Config{DataDir: dataDir, BootstrapAdminUsername: "tester", BootstrapAdminPassword: "secret-pass",
		SessionSecret: "test-session-secret-123456", PublicBaseURL: "http://127.0.0.1:9999", AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	again := httptest.NewServer(reopened.Handler())
	defer again.Close()
	if got := checkBackupOf(t, loggedInClient(t, again.URL, "tester", "secret-pass"), again.URL, candidate(photo)); len(got.Known) != 1 {
		t.Fatalf("after a restart = %+v", got)
	}
}

func TestBackupRecognizesOrdinaryUploads(t *testing.T) {
	_, server, _ := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	uploadToDrive(t, client, server.URL, "", "holiday.jpg", []byte("\xff\xd8\xff one"))
	got := checkBackupOf(t, client, server.URL, candidate([]byte("\xff\xd8\xff one")), candidate([]byte("\xff\xd8\xff two")))
	if !slices.Equal(got.Known, []string{testContentHash([]byte("\xff\xd8\xff one"))}) || len(got.Removed) != 0 {
		t.Fatalf("check = %+v", got)
	}
}

func TestBackupLeavesDeletedFilesAlone(t *testing.T) {
	_, server, _ := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	photo := []byte("\xff\xd8\xff blurry")
	hash := []string{testContentHash(photo)}
	node := backUp(t, client, server.URL, "IMG_0003.JPG", photo, "", nil)
	expect := func(step string, known, removed []string) {
		t.Helper()
		if got := checkBackupOf(t, client, server.URL, candidate(photo)); !slices.Equal(got.Known, known) || !slices.Equal(got.Removed, removed) {
			t.Fatalf("%s: check = %+v", step, got)
		}
	}
	expect("stored", hash, []string{})
	// Deleting the month folder takes the photo with it, though only the folder is marked.
	if code, raw := driveDo(t, client, http.MethodDelete, server.URL+"/api/drive/nodes/"+node.ParentID, ""); code != http.StatusNoContent {
		t.Fatalf("trash status=%d body=%s", code, raw)
	}
	expect("in the recycle bin", []string{}, hash)
	code, raw := driveDo(t, client, http.MethodPost, server.URL+"/api/drive/restore", `{"id":"`+node.ParentID+`"}`)
	mustDriveNode(t, code, raw, http.StatusOK)
	expect("restored", hash, []string{})
	if code, raw := driveDo(t, client, http.MethodDelete, server.URL+"/api/drive/nodes/"+node.ID+"?permanent=1", ""); code != http.StatusNoContent {
		t.Fatalf("purge status=%d body=%s", code, raw)
	}
	expect("deleted for good", []string{}, hash)
	// The user can still ask for it.
	backUp(t, client, server.URL, "IMG_0003.JPG", photo, "", nil)
	expect("sent again", hash, []string{})
}

func TestBackupRefusesDamagedUploads(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	uploadID := uploadBytes(t, client, server.URL, "IMG_0004.JPG", []byte("\xff\xd8\xff damaged on the way"))
	fields := map[string]string{"uploadId": uploadID, "hash": testContentHash([]byte("\xff\xd8\xff original")), "month": "2026-12"}
	if code, _, raw := finishBackup(t, client, server.URL, fields, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("status=%d body=%s", code, raw)
	}
	if n := storedDriveFiles(t, dataDir); n != 0 {
		t.Fatalf("%d files kept", n)
	}
	if got := driveList(t, client, server.URL, "scope=mine"); len(got.Items) != 0 {
		t.Fatalf("root = %+v", got.Items)
	}
	// The bad bytes are gone, so the client starts over instead of resuming them.
	if code, _, _ := uploadDo(t, client, http.MethodGet, server.URL+"/api/uploads/"+uploadID, -1, "", nil); code != http.StatusNotFound {
		t.Fatalf("upload status=%d, want 404", code)
	}

	for name, value := range map[string]string{"hash": "ABC", "alias": "x", "month": "2026-13", "takenOn": "yesterday"} {
		bad := map[string]string{"uploadId": uploadID, "hash": testContentHash(nil), "month": "2026-12"}
		bad[name] = value
		if code, _, raw := finishBackup(t, client, server.URL, bad, nil); code != http.StatusBadRequest {
			t.Fatalf("%s=%q status=%d body=%s", name, value, code, raw)
		}
	}
}

// iOS re-encodes a video each time it is picked, so only the alias recognizes it.
func TestBackupRecognizesReencodedVideos(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	alias, otherAlias := testContentHash([]byte("img_0005|2026-12-25|12.3")), testContentHash([]byte("img_0006|2026-12-25|4.5"))
	first, second := []byte("first export"), []byte("second export, other bytes")
	node := backUp(t, client, server.URL, "IMG_0005.MOV", first, alias, nil)

	picked := candidate(second)
	picked.Alias = alias
	different := candidate([]byte("another video"))
	different.Alias = otherAlias
	if got := checkBackupOf(t, client, server.URL, picked, different); !slices.Equal(got.Known, []string{picked.Hash}) || len(got.Removed) != 0 {
		t.Fatalf("check = %+v", got)
	}
	uploadID := uploadBytes(t, client, server.URL, "IMG_0005.MOV", second)
	code, same, raw := finishBackup(t, client, server.URL, map[string]string{"uploadId": uploadID, "hash": picked.Hash, "alias": alias, "month": "2026-12"}, nil)
	if code != http.StatusOK || same.ID != node.ID || storedDriveFiles(t, dataDir) != 1 {
		t.Fatalf("second export status=%d body=%s", code, raw)
	}
	if code, _ := driveDo(t, client, http.MethodDelete, server.URL+"/api/drive/nodes/"+node.ID, ""); code != http.StatusNoContent {
		t.Fatalf("trash status=%d", code)
	}
	if got := checkBackupOf(t, client, server.URL, picked); len(got.Known) != 0 || !slices.Equal(got.Removed, []string{picked.Hash}) {
		t.Fatalf("after deleting it = %+v", got)
	}
}

func TestBackupKeepsHEICAndShowsItsPreview(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	original := []byte("original HEIC bytes")
	node := backUp(t, client, server.URL, "IMG_0007.HEIC", original, "", testJPEG)
	if node.Name != "IMG_0007.HEIC" || node.MimeType != "image/heic" || node.PreviewURL == "" || node.InlineURL != "" {
		t.Fatalf("node = %+v", node)
	}
	if code, body := driveDo(t, client, http.MethodGet, server.URL+node.URL, ""); code != http.StatusOK || body != string(original) {
		t.Fatalf("download status=%d body=%q", code, body)
	}
	resp, err := client.Get(server.URL + node.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}
	preview, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" || !bytes.Equal(preview, testJPEG) {
		t.Fatalf("preview status=%d type=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), preview)
	}

	// A copy has its own preview, which outlives the original's.
	if code, raw := driveDo(t, client, http.MethodPost, server.URL+"/api/drive/batch", `{"action":"copy","ids":["`+node.ID+`"],"targetId":""}`); code != http.StatusOK {
		t.Fatalf("copy status=%d body=%s", code, raw)
	}
	if code, _ := driveDo(t, client, http.MethodDelete, server.URL+"/api/drive/nodes/"+node.ID+"?permanent=1", ""); code != http.StatusNoContent {
		t.Fatalf("purge status=%d", code)
	}
	if left, _ := os.ReadDir(filepath.Join(dataDir, "previews")); len(left) != 1 {
		t.Fatalf("%d previews left, want the copy's", len(left))
	}
	var copied DriveNode
	for _, item := range driveList(t, client, server.URL, "scope=mine").Items {
		if item.Kind == driveFile {
			copied = item
		}
	}
	if copied.PreviewURL == "" {
		t.Fatalf("copy = %+v", copied)
	}
	if got := checkBackupOf(t, client, server.URL, candidate(original)); len(got.Known) != 1 {
		t.Fatalf("the copy does not count as backed up: %+v", got)
	}

	// Something that is not a JPEG is not served as one.
	if odd := backUp(t, client, server.URL, "IMG_0008.HEIC", []byte("more HEIC bytes"), "", []byte("<html>")); odd.PreviewURL != "" {
		t.Fatalf("node = %+v", odd)
	}
}

func TestBackupIsPerUserAndReportsRoom(t *testing.T) {
	application, server, _ := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, owner, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")
	photo := []byte("\xff\xd8\xff alice")
	backUp(t, alice, server.URL, "IMG_0009.JPG", photo, "", nil)
	if got := checkBackupOf(t, owner, server.URL, candidate(photo)); len(got.Known)+len(got.Removed) != 0 {
		t.Fatalf("another user's photo counts: %+v", got)
	}

	room := func() *int64 {
		t.Helper()
		code, raw := driveDo(t, owner, http.MethodGet, server.URL+"/api/drive/backup", "")
		var summary struct {
			AvailableBytes *int64 `json:"availableBytes"`
		}
		if err := json.Unmarshal([]byte(raw), &summary); err != nil || code != http.StatusOK {
			t.Fatalf("summary status=%d body=%s", code, raw)
		}
		return summary.AvailableBytes
	}
	for free, want := range map[int64]int64{backupDiskReserve + 1000: 1000, backupDiskReserve - 1: 0} {
		application.diskFree = func(string) (int64, bool) { return free, true }
		if got := room(); got == nil || *got != want {
			t.Fatalf("free %d: room = %v", free, got)
		}
	}
	application.diskFree = func(string) (int64, bool) { return 0, false }
	if got := room(); got != nil {
		t.Fatalf("unknown free space reported as %d", *got)
	}

	many := make([]backupCandidate, maxBackupCheck+1)
	for i := range many {
		many[i] = candidate([]byte(strconv.Itoa(i)))
	}
	body, _ := json.Marshal(map[string]any{"files": many})
	if code, _ := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/backup/check", string(body)); code != http.StatusBadRequest {
		t.Fatalf("oversized check status=%d", code)
	}
	if got := checkBackupOf(t, owner, server.URL, many[:maxBackupCheck]...); len(got.Known) != 0 {
		t.Fatalf("full check = %+v", got)
	}
}
