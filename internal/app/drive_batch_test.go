package app

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func driveBatch(t *testing.T, client *http.Client, baseURL, action, targetID string, ids ...string) driveBatchResult {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"action": action, "ids": ids, "targetId": targetID})
	code, raw := driveDo(t, client, http.MethodPost, baseURL+"/api/drive/batch", string(body))
	if code != http.StatusOK {
		t.Fatalf("batch %s status=%d body=%s", action, code, raw)
	}
	var result driveBatchResult
	_ = json.Unmarshal([]byte(raw), &result)
	return result
}

func driveNames(listing driveListing) string {
	names := make([]string, 0, len(listing.Items))
	for _, n := range listing.Items {
		names = append(names, n.Name)
	}
	return strings.Join(names, ",")
}

func TestDriveBatchMoveCopyTrash(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, owner, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	code, raw := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"src"}`)
	src := mustDriveNode(t, code, raw, http.StatusCreated)
	code, raw = driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"dst"}`)
	dst := mustDriveNode(t, code, raw, http.StatusCreated)
	code, raw = driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"`+src.ID+`","name":"sub"}`)
	sub := mustDriveNode(t, code, raw, http.StatusCreated)
	a := uploadToDrive(t, owner, server.URL, src.ID, "a.txt", []byte("aaa"))
	b := uploadToDrive(t, owner, server.URL, src.ID, "b.txt", []byte("bbb"))
	deep := uploadToDrive(t, owner, server.URL, sub.ID, "deep.txt", []byte("deep"))
	gone := uploadToDrive(t, owner, server.URL, sub.ID, "gone.txt", []byte("gone"))
	if code, _ := driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/nodes/"+gone.ID, ""); code != http.StatusNoContent {
		t.Fatalf("trash gone status=%d", code)
	}

	// Copy a folder and a file into dst: the folder comes with what is inside it (not the
	// trashed file), and the copies are new, private nodes with their own stored files.
	if res := driveBatch(t, owner, server.URL, "copy", dst.ID, sub.ID, a.ID); res.Done != 2 || len(res.Failed) != 0 {
		t.Fatalf("copy result = %+v", res)
	}
	inDst := driveList(t, owner, server.URL, "folder="+dst.ID)
	if got := driveNames(inDst); got != "sub,a.txt" {
		t.Fatalf("dst after copy = %s", got)
	}
	subCopy := inDst.Items[0]
	if subCopy.ID == sub.ID || subCopy.Visibility != "private" || subCopy.FileCount == nil || *subCopy.FileCount != 1 {
		t.Fatalf("copied folder = %+v", subCopy)
	}
	inSubCopy := driveList(t, owner, server.URL, "folder="+subCopy.ID)
	if got := driveNames(inSubCopy); got != "deep.txt" {
		t.Fatalf("copied subfolder = %s", got)
	}
	deepCopy := inSubCopy.Items[0]
	if code, body := driveDo(t, owner, http.MethodGet, server.URL+deepCopy.URL, ""); code != http.StatusOK || body != "deep" {
		t.Fatalf("copied file download status=%d body=%q", code, body)
	}
	if deepCopy.ID == deep.ID {
		t.Fatalf("copy reused the node id")
	}

	// Copying into the same folder renames; copying a folder into itself fails.
	if res := driveBatch(t, owner, server.URL, "copy", src.ID, a.ID); res.Done != 1 {
		t.Fatalf("copy beside = %+v", res)
	}
	if res := driveBatch(t, owner, server.URL, "copy", sub.ID, sub.ID); res.Done != 0 || len(res.Failed) != 1 || res.Failed[0].Name != "sub" {
		t.Fatalf("copy into itself = %+v", res)
	}
	if got := driveNames(driveList(t, owner, server.URL, "folder="+src.ID)); got != "sub,a (2).txt,a.txt,b.txt" {
		t.Fatalf("src after copy beside = %s", got)
	}

	// Move: a name clash in dst fails for that item only.
	res := driveBatch(t, owner, server.URL, "move", dst.ID, a.ID, b.ID)
	if res.Done != 1 || len(res.Failed) != 1 || res.Failed[0].ID != a.ID {
		t.Fatalf("move result = %+v", res)
	}
	if got := driveNames(driveList(t, owner, server.URL, "folder="+dst.ID)); got != "sub,a.txt,b.txt" {
		t.Fatalf("dst after move = %s", got)
	}

	// Deleting a copy leaves the original's file in place.
	if res := driveBatch(t, owner, server.URL, "trash", "", subCopy.ID, b.ID); res.Done != 2 {
		t.Fatalf("trash result = %+v", res)
	}
	if code, _ := driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/trash", ""); code != http.StatusNoContent {
		t.Fatalf("empty trash status=%d", code)
	}
	if code, body := driveDo(t, owner, http.MethodGet, server.URL+deep.URL, ""); code != http.StatusOK || body != "deep" {
		t.Fatalf("original after purging copy status=%d body=%q", code, body)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "files", "drive", deepCopy.StoredName)); !os.IsNotExist(err) {
		t.Fatalf("copied file still on disk: %v", err)
	}

	// Others: alice cannot trash or move the owner's nodes, cannot copy private ones,
	// and can copy shared ones into her own drive.
	if res := driveBatch(t, alice, server.URL, "trash", "", a.ID); res.Done != 0 {
		t.Fatalf("alice trash = %+v", res)
	}
	if res := driveBatch(t, alice, server.URL, "copy", "", sub.ID); res.Done != 0 {
		t.Fatalf("alice copy private = %+v", res)
	}
	if res := driveBatch(t, alice, server.URL, "copy", src.ID, a.ID); res.Done != 0 {
		t.Fatalf("alice copy into owner's folder = %+v", res)
	}
	code, raw = driveDo(t, owner, http.MethodPatch, server.URL+"/api/drive/nodes/"+src.ID, `{"visibility":"shared"}`)
	mustDriveNode(t, code, raw, http.StatusOK)
	if res := driveBatch(t, alice, server.URL, "copy", "", sub.ID); res.Done != 1 {
		t.Fatalf("alice copy shared = %+v", res)
	}
	mine := driveList(t, alice, server.URL, "scope=mine")
	if got := driveNames(mine); got != "sub" || mine.Items[0].Owner != "alice" {
		t.Fatalf("alice drive after copy = %+v", mine.Items)
	}

	for _, body := range []string{`{"action":"copy","ids":[]}`, `{"action":"zap","ids":["` + a.ID + `"]}`} {
		if code, _ := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/batch", body); code != http.StatusBadRequest {
			t.Fatalf("batch %s status=%d, want 400", body, code)
		}
	}
}

func TestDriveBatchRestorePurge(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, owner, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	code, raw := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"box"}`)
	box := mustDriveNode(t, code, raw, http.StatusCreated)
	a := uploadToDrive(t, owner, server.URL, box.ID, "a.txt", []byte("aaa"))
	b := uploadToDrive(t, owner, server.URL, box.ID, "b.txt", []byte("bbb"))
	c := uploadToDrive(t, owner, server.URL, "", "c.txt", []byte("ccc"))
	if res := driveBatch(t, owner, server.URL, "trash", "", a.ID, b.ID, c.ID); res.Done != 3 {
		t.Fatalf("trash = %+v", res)
	}
	// A new a.txt takes the name, so restoring the old one renames it.
	uploadToDrive(t, owner, server.URL, box.ID, "a.txt", []byte("new"))

	if res := driveBatch(t, alice, server.URL, "restore", "", a.ID); res.Done != 0 {
		t.Fatalf("alice restore = %+v", res)
	}
	if res := driveBatch(t, alice, server.URL, "purge", "", a.ID); res.Done != 0 {
		t.Fatalf("alice purge = %+v", res)
	}
	if res := driveBatch(t, owner, server.URL, "restore", "", a.ID, b.ID, box.ID); res.Done != 2 || len(res.Failed) != 1 || res.Failed[0].ID != box.ID {
		t.Fatalf("restore = %+v", res)
	}
	if got := driveNames(driveList(t, owner, server.URL, "folder="+box.ID)); got != "a (2).txt,a.txt,b.txt" {
		t.Fatalf("box after restore = %s", got)
	}

	if res := driveBatch(t, owner, server.URL, "purge", "", c.ID); res.Done != 1 {
		t.Fatalf("purge = %+v", res)
	}
	if got := driveList(t, owner, server.URL, "scope=trash"); len(got.Items) != 0 {
		t.Fatalf("trash after purge = %+v", got.Items)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "files", "drive", c.StoredName)); !os.IsNotExist(err) {
		t.Fatalf("purged file still on disk: %v", err)
	}
}
