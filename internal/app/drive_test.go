package app

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func driveDo(t *testing.T, client *http.Client, method, rawURL, body string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, rawURL, reader)
	req.Header.Set("Origin", "http://127.0.0.1:9999")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func mustDriveNode(t *testing.T, code int, raw string, want int) DriveNode {
	t.Helper()
	if code != want {
		t.Fatalf("status=%d want %d body=%s", code, want, raw)
	}
	var n DriveNode
	_ = json.Unmarshal([]byte(raw), &n)
	return n
}

func driveList(t *testing.T, client *http.Client, baseURL, query string) driveListing {
	t.Helper()
	code, raw := driveDo(t, client, http.MethodGet, baseURL+"/api/drive/list?"+query, "")
	if code != http.StatusOK {
		t.Fatalf("list %s status=%d body=%s", query, code, raw)
	}
	var listing driveListing
	_ = json.Unmarshal([]byte(raw), &listing)
	return listing
}

func uploadToDrive(t *testing.T, client *http.Client, baseURL, parentID, name string, content []byte) DriveNode {
	t.Helper()
	up := startTestUpload(t, client, baseURL, name, len(content))
	if len(content) > 0 {
		if code, _, raw := uploadDo(t, client, http.MethodPut, baseURL+"/api/uploads/"+up.ID, 0, "", bytes.NewReader(content)); code != http.StatusOK {
			t.Fatalf("upload chunk status=%d body=%s", code, raw)
		}
	}
	code, raw := driveDo(t, client, http.MethodPost, baseURL+"/api/drive/files", `{"parentId":"`+parentID+`","uploadId":"`+up.ID+`"}`)
	return mustDriveNode(t, code, raw, http.StatusCreated)
}

func TestDriveFoldersFilesAndSharing(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, owner, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	code, raw := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"项目"}`)
	docs := mustDriveNode(t, code, raw, http.StatusCreated)
	code, raw = driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"`+docs.ID+`","name":"子目录"}`)
	sub := mustDriveNode(t, code, raw, http.StatusCreated)
	if code, _ := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"项目"}`); code != http.StatusConflict {
		t.Fatalf("duplicate folder status=%d, want 409", code)
	}

	file := uploadToDrive(t, owner, server.URL, docs.ID, "report.txt", []byte("hello drive"))
	again := uploadToDrive(t, owner, server.URL, docs.ID, "report.txt", []byte("second"))
	if file.Name != "report.txt" || again.Name != "report (2).txt" || file.MimeType != "text/plain" {
		t.Fatalf("names = %q, %q (type %q)", file.Name, again.Name, file.MimeType)
	}

	listing := driveList(t, owner, server.URL, "folder="+docs.ID)
	if len(listing.Items) != 3 || listing.Items[0].ID != sub.ID || len(listing.Path) != 1 {
		t.Fatalf("folder listing = %+v", listing)
	}

	// Private until shared: alice can neither list nor download.
	if code, _ := driveDo(t, alice, http.MethodGet, server.URL+"/api/drive/list?folder="+docs.ID, ""); code != http.StatusNotFound {
		t.Fatalf("alice list private status=%d", code)
	}
	if code, _ := driveDo(t, alice, http.MethodGet, server.URL+file.URL, ""); code != http.StatusNotFound {
		t.Fatalf("alice download private status=%d", code)
	}
	if got := driveList(t, alice, server.URL, "scope=shared"); len(got.Items) != 0 {
		t.Fatalf("shared roots before sharing = %+v", got.Items)
	}

	// Sharing the folder shares everything inside, read-only.
	code, raw = driveDo(t, owner, http.MethodPatch, server.URL+"/api/drive/nodes/"+docs.ID, `{"visibility":"shared"}`)
	mustDriveNode(t, code, raw, http.StatusOK)
	shared := driveList(t, alice, server.URL, "scope=shared")
	if len(shared.Items) != 1 || shared.Items[0].ID != docs.ID {
		t.Fatalf("shared roots = %+v", shared.Items)
	}
	inside := driveList(t, alice, server.URL, "folder="+sub.ID)
	if len(inside.Path) != 2 || inside.Path[0].ID != docs.ID || !inside.Folder.SharedByParent {
		t.Fatalf("alice path into shared folder = %+v", inside)
	}
	if code, body := driveDo(t, alice, http.MethodGet, server.URL+file.URL, ""); code != http.StatusOK || body != "hello drive" {
		t.Fatalf("alice download shared status=%d body=%q", code, body)
	}
	if code, _ := driveDo(t, alice, http.MethodPatch, server.URL+"/api/drive/nodes/"+file.ID, `{"name":"x.txt"}`); code != http.StatusNotFound {
		t.Fatalf("alice rename status=%d, want 404", code)
	}
	if code, _ := driveDo(t, alice, http.MethodDelete, server.URL+"/api/drive/nodes/"+file.ID, ""); code != http.StatusNotFound {
		t.Fatalf("alice delete status=%d, want 404", code)
	}
	if code, _ := driveDo(t, alice, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"`+docs.ID+`","name":"intruder"}`); code != http.StatusNotFound {
		t.Fatalf("alice create in shared folder status=%d, want 404", code)
	}

	// Rename and move; a folder cannot move into itself.
	code, raw = driveDo(t, owner, http.MethodPatch, server.URL+"/api/drive/nodes/"+again.ID, `{"name":"final.txt","parentId":"`+sub.ID+`"}`)
	moved := mustDriveNode(t, code, raw, http.StatusOK)
	if moved.Name != "final.txt" || moved.ParentID != sub.ID || !moved.SharedByParent {
		t.Fatalf("moved = %+v", moved)
	}
	if code, _ := driveDo(t, owner, http.MethodPatch, server.URL+"/api/drive/nodes/"+docs.ID, `{"parentId":"`+sub.ID+`"}`); code != http.StatusBadRequest {
		t.Fatalf("move into descendant status=%d, want 400", code)
	}

	// Deleting moves the folder to the recycle bin: hidden everywhere, files kept.
	if code, raw := driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/nodes/"+docs.ID, ""); code != http.StatusNoContent {
		t.Fatalf("trash folder status=%d body=%s", code, raw)
	}
	if got := driveList(t, owner, server.URL, ""); len(got.Items) != 0 {
		t.Fatalf("root after trash = %+v", got.Items)
	}
	if got := driveList(t, alice, server.URL, "scope=shared"); len(got.Items) != 0 {
		t.Fatalf("shared roots after trash = %+v", got.Items)
	}
	if code, _ := driveDo(t, alice, http.MethodGet, server.URL+file.URL, ""); code != http.StatusNotFound {
		t.Fatalf("download from trashed folder status=%d, want 404", code)
	}
	trash := driveList(t, owner, server.URL, "scope=trash")
	if len(trash.Items) != 1 || trash.Items[0].ID != docs.ID || trash.Items[0].TrashedAt == "" {
		t.Fatalf("trash = %+v", trash.Items)
	}
	if got := driveList(t, alice, server.URL, "scope=trash"); len(got.Items) != 0 {
		t.Fatalf("alice sees owner's trash: %+v", got.Items)
	}

	// Restore brings it back with its contents and sharing.
	code, raw = driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/restore", `{"id":"`+docs.ID+`"}`)
	mustDriveNode(t, code, raw, http.StatusOK)
	if code, body := driveDo(t, alice, http.MethodGet, server.URL+file.URL, ""); code != http.StatusOK || body != "hello drive" {
		t.Fatalf("download after restore status=%d body=%q", code, body)
	}

	// Emptying the bin removes everything below the folder, files included.
	if code, _ := driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/nodes/"+docs.ID, ""); code != http.StatusNoContent {
		t.Fatalf("trash again status=%d", code)
	}
	if code, raw := driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/trash", ""); code != http.StatusNoContent {
		t.Fatalf("empty trash status=%d body=%s", code, raw)
	}
	if got := driveList(t, owner, server.URL, "scope=trash"); len(got.Items) != 0 {
		t.Fatalf("trash after emptying = %+v", got.Items)
	}
	for _, stored := range []string{file.StoredName, again.StoredName} {
		if _, err := os.Stat(filepath.Join(dataDir, "files", "drive", stored)); !os.IsNotExist(err) {
			t.Fatalf("drive file %s still on disk: %v", stored, err)
		}
	}
}

func TestDriveTrashRestoreRenamesAndFallsBackToRoot(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	c := loggedInClient(t, server.URL, "tester", "secret-pass")
	code, raw := driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"A"}`)
	folder := mustDriveNode(t, code, raw, http.StatusCreated)
	f1 := uploadToDrive(t, c, server.URL, folder.ID, "a.txt", []byte("one"))

	// The name is free again once the original is in the bin; restoring the original renames it.
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+f1.ID, "")
	f2 := uploadToDrive(t, c, server.URL, folder.ID, "a.txt", []byte("two"))
	if f2.Name != "a.txt" {
		t.Fatalf("new file name = %q", f2.Name)
	}
	code, raw = driveDo(t, c, http.MethodPost, server.URL+"/api/drive/restore", `{"id":"`+f1.ID+`"}`)
	if restored := mustDriveNode(t, code, raw, http.StatusOK); restored.Name != "a (2).txt" || restored.ParentID != folder.ID {
		t.Fatalf("restored = %+v", restored)
	}

	// A file whose folder is itself in the bin comes back to the root.
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+f2.ID, "")
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+folder.ID, "")
	trash := driveList(t, c, server.URL, "scope=trash")
	if len(trash.Items) != 2 {
		t.Fatalf("trash = %+v", trash.Items)
	}
	code, raw = driveDo(t, c, http.MethodPost, server.URL+"/api/drive/restore", `{"id":"`+f2.ID+`"}`)
	if restored := mustDriveNode(t, code, raw, http.StatusOK); restored.ParentID != "" {
		t.Fatalf("restored into trashed folder: %+v", restored)
	}

	// Permanent delete of a single bin entry.
	if code, _ := driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+folder.ID+"?permanent=1", ""); code != http.StatusNoContent {
		t.Fatalf("permanent delete status=%d", code)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "files", "drive", f1.StoredName)); !os.IsNotExist(err) {
		t.Fatalf("file inside purged folder still on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "files", "drive", f2.StoredName)); err != nil {
		t.Fatalf("restored file missing: %v", err)
	}
}

func TestDriveSearchAndZip(t *testing.T) {
	_, server, _ := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, owner, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	code, raw := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"报告"}`)
	reports := mustDriveNode(t, code, raw, http.StatusCreated)
	code, raw = driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"`+reports.ID+`","name":"2026"}`)
	year := mustDriveNode(t, code, raw, http.StatusCreated)
	uploadToDrive(t, owner, server.URL, year.ID, "年度报告.txt", []byte("annual"))
	uploadToDrive(t, owner, server.URL, reports.ID, "50%_done.txt", []byte("half"))
	gone := uploadToDrive(t, owner, server.URL, reports.ID, "旧报告.txt", []byte("old"))
	driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/nodes/"+gone.ID, "")

	search := func(c *http.Client, query string) driveListing {
		t.Helper()
		code, raw := driveDo(t, c, http.MethodGet, server.URL+"/api/drive/search?"+query, "")
		if code != http.StatusOK {
			t.Fatalf("search %s status=%d body=%s", query, code, raw)
		}
		var listing driveListing
		_ = json.Unmarshal([]byte(raw), &listing)
		return listing
	}
	got := search(owner, "scope=mine&q=%E6%8A%A5%E5%91%8A") // 报告
	names := map[string]string{}
	for _, n := range got.Items {
		names[n.Name] = n.Location
	}
	if len(got.Items) != 2 || names["年度报告.txt"] != "报告/2026" || names["报告"] != "" {
		t.Fatalf("search 报告 = %+v", got.Items)
	}
	// LIKE wildcards in the query are literal.
	if got := search(owner, "scope=mine&q=%25_"); len(got.Items) != 1 || got.Items[0].Name != "50%_done.txt" {
		t.Fatalf("search %%_ = %+v", got.Items)
	}
	if got := search(alice, "scope=shared&q=%E6%8A%A5%E5%91%8A"); len(got.Items) != 0 {
		t.Fatalf("alice finds private files: %+v", got.Items)
	}
	driveDo(t, owner, http.MethodPatch, server.URL+"/api/drive/nodes/"+year.ID, `{"visibility":"shared"}`)
	if got := search(alice, "scope=shared&q=%E5%B9%B4%E5%BA%A6"); len(got.Items) != 1 || got.Items[0].Location != "2026" {
		t.Fatalf("alice shared search = %+v", got.Items)
	}

	// Zip of the whole folder: nested paths, trashed file left out.
	resp, err := owner.Get(server.URL + "/api/drive/zip/" + reports.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("zip status=%d type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("zip read: %v", err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		content, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(content)
	}
	if files["报告/2026/年度报告.txt"] != "annual" || files["报告/50%_done.txt"] != "half" || len(files) != 4 {
		t.Fatalf("zip entries = %v", files)
	}
	// Others can zip only what is shared with them.
	if code, _ := driveDo(t, alice, http.MethodGet, server.URL+"/api/drive/zip/"+reports.ID, ""); code != http.StatusNotFound {
		t.Fatalf("alice zip private status=%d", code)
	}
	if code, _ := driveDo(t, alice, http.MethodGet, server.URL+"/api/drive/zip/"+year.ID, ""); code != http.StatusOK {
		t.Fatalf("alice zip shared status=%d", code)
	}
}

func TestSaveClipboardAttachmentToDrive(t *testing.T) {
	_, server, dataDir := newTestServer(t)
	client := loggedInClient(t, server.URL, "tester", "secret-pass")
	item, _ := createItem(t, client, server.URL, dataDir, "note", "photo.png", []byte("\x89PNG\r\n\x1a\n"+strings.Repeat("\x00", 32)))
	att := item.Attachments[0]
	code, raw := driveDo(t, client, http.MethodPost, server.URL+"/api/drive/save", `{"parentId":"","itemId":"`+item.ID+`","storedName":"`+att.StoredName+`"}`)
	node := mustDriveNode(t, code, raw, http.StatusCreated)
	if node.Name != "photo.png" || node.MimeType != "image/png" || node.PreviewURL == "" || node.Size != att.Size {
		t.Fatalf("saved node = %+v", node)
	}
	// The drive copy outlives the clipboard item.
	if code, _ := driveDo(t, client, http.MethodDelete, server.URL+"/api/items/"+item.ID, ""); code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("delete item status=%d", code)
	}
	if code, _ := driveDo(t, client, http.MethodGet, server.URL+node.PreviewURL, ""); code != http.StatusOK {
		t.Fatalf("preview after item delete status=%d", code)
	}
}

func TestDriveTrashExpiresAfterRetention(t *testing.T) {
	application, server, dataDir := newTestServer(t)
	c := loggedInClient(t, server.URL, "tester", "secret-pass")
	old := uploadToDrive(t, c, server.URL, "", "old.txt", []byte("old"))
	recent := uploadToDrive(t, c, server.URL, "", "recent.txt", []byte("recent"))
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+old.ID, "")
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+recent.ID, "")
	expired := time.Now().UTC().Add(-driveTrashRetention - time.Hour).Format(time.RFC3339Nano)
	if _, err := application.db.Exec(`UPDATE drive_nodes SET trashed_at = ? WHERE id = ?`, expired, old.ID); err != nil {
		t.Fatal(err)
	}
	trash := driveList(t, c, server.URL, "scope=trash") // listing the bin purges expired entries
	if len(trash.Items) != 1 || trash.Items[0].ID != recent.ID {
		t.Fatalf("trash after expiry = %+v", trash.Items)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "files", "drive", old.StoredName)); !os.IsNotExist(err) {
		t.Fatalf("expired file still on disk: %v", err)
	}
}

func TestDriveEnsureFolderPath(t *testing.T) {
	_, server, _ := newTestServer(t)
	c := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, c, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	code, raw := driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"","path":"照片/2024/旅行"}`)
	trip := mustDriveNode(t, code, raw, http.StatusOK)
	if trip.Name != "旅行" {
		t.Fatalf("ensured = %+v", trip)
	}
	// Ensuring again, or a sibling below the same folders, reuses what exists.
	code, raw = driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"","path":"照片/2024/旅行"}`)
	if again := mustDriveNode(t, code, raw, http.StatusOK); again.ID != trip.ID {
		t.Fatalf("second ensure made a new folder: %+v", again)
	}
	code, raw = driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"","path":"照片/2024/家"}`)
	home := mustDriveNode(t, code, raw, http.StatusOK)
	if home.ParentID != trip.ParentID {
		t.Fatalf("sibling not under the same 2024 folder: %+v vs %+v", home, trip)
	}
	if root := driveList(t, c, server.URL, ""); len(root.Items) != 1 {
		t.Fatalf("root = %+v", root.Items)
	}

	// A file in the way is a conflict; bad segments and other users' folders are refused.
	uploadToDrive(t, c, server.URL, trip.ID, "notes", []byte("x"))
	if code, raw := driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"`+trip.ID+`","path":"notes/sub"}`); code != http.StatusConflict {
		t.Fatalf("file in the way status=%d body=%s", code, raw)
	}
	if code, _ := driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"","path":"a/../b"}`); code != http.StatusBadRequest {
		t.Fatalf("dot-dot segment status=%d", code)
	}
	if code, _ := driveDo(t, alice, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"`+trip.ID+`","path":"x"}`); code != http.StatusNotFound {
		t.Fatalf("other user's folder status=%d", code)
	}
	// A trashed folder is not reused: a fresh one takes its name.
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+home.ID, "")
	code, raw = driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"","path":"照片/2024/家"}`)
	if fresh := mustDriveNode(t, code, raw, http.StatusOK); fresh.ID == home.ID {
		t.Fatalf("reused a trashed folder")
	}
}

func TestDriveFolderStats(t *testing.T) {
	_, server, _ := newTestServer(t)
	c := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, c, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")

	code, raw := driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders/ensure", `{"parentId":"","path":"资料/照片/2024"}`)
	year := mustDriveNode(t, code, raw, http.StatusOK)
	photos := year.ParentID
	code, raw = driveDo(t, c, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"空的"}`)
	mustDriveNode(t, code, raw, http.StatusCreated)
	root := driveList(t, c, server.URL, "")
	var docsID string
	for _, n := range root.Items {
		if n.Name == "资料" {
			docsID = n.ID
		}
	}

	uploadToDrive(t, c, server.URL, docsID, "a.txt", []byte("12345"))               // 5 bytes in 资料
	uploadToDrive(t, c, server.URL, photos, "b.txt", []byte("1234567890"))          // 10 bytes in 照片
	uploadToDrive(t, c, server.URL, year.ID, "c.txt", []byte("123"))                // 3 bytes in 2024
	trashed := uploadToDrive(t, c, server.URL, year.ID, "d.txt", []byte("1234567")) // trashed below
	uploadToDrive(t, c, server.URL, "", "top.txt", []byte("xx"))                    // root file, no stats

	want := func(t *testing.T, n DriveNode, files, bytes int64) {
		t.Helper()
		if n.FileCount == nil || n.TotalSize == nil || *n.FileCount != files || *n.TotalSize != bytes {
			var gotFiles, gotBytes any
			if n.FileCount != nil {
				gotFiles = *n.FileCount
			}
			if n.TotalSize != nil {
				gotBytes = *n.TotalSize
			}
			t.Fatalf("%s stats = %v files / %v bytes, want %d / %d", n.Name, gotFiles, gotBytes, files, bytes)
		}
	}
	byName := func(items []DriveNode, name string) DriveNode {
		t.Helper()
		for _, n := range items {
			if n.Name == name {
				return n
			}
		}
		t.Fatalf("%q not in %+v", name, items)
		return DriveNode{}
	}

	root = driveList(t, c, server.URL, "")
	want(t, byName(root.Items, "资料"), 4, 25)
	want(t, byName(root.Items, "空的"), 0, 0)
	if top := byName(root.Items, "top.txt"); top.FileCount != nil || top.TotalSize != nil {
		t.Fatalf("file carries folder stats: %+v", top)
	}

	// Trashed files stop counting; the folder being listed carries its own totals.
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+trashed.ID, "")
	inside := driveList(t, c, server.URL, "folder="+docsID)
	want(t, *inside.Folder, 3, 18)
	want(t, byName(inside.Items, "照片"), 2, 13)

	// A folder in the recycle bin still shows what a restore would bring back.
	driveDo(t, c, http.MethodDelete, server.URL+"/api/drive/nodes/"+photos, "")
	bin := driveList(t, c, server.URL, "scope=trash")
	want(t, byName(bin.Items, "照片"), 2, 13)
	want(t, *driveList(t, c, server.URL, "folder="+docsID).Folder, 1, 5)

	// Search results and other users' views of a shared folder carry the same numbers.
	code, raw = driveDo(t, c, http.MethodGet, server.URL+"/api/drive/search?q="+"%E8%B5%84%E6%96%99", "")
	if code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", code, raw)
	}
	var found driveListing
	_ = json.Unmarshal([]byte(raw), &found)
	want(t, byName(found.Items, "资料"), 1, 5)
	driveDo(t, c, http.MethodPatch, server.URL+"/api/drive/nodes/"+docsID, `{"visibility":"shared"}`)
	want(t, byName(driveList(t, alice, server.URL, "scope=shared").Items, "资料"), 1, 5)
}
