package app

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func createLink(t *testing.T, client *http.Client, baseURL, body string) DriveLink {
	t.Helper()
	code, raw := driveDo(t, client, http.MethodPost, baseURL+"/api/drive/links", body)
	if code != http.StatusCreated {
		t.Fatalf("create link status=%d body=%s", code, raw)
	}
	var link DriveLink
	_ = json.Unmarshal([]byte(raw), &link)
	return link
}

func listLinks(t *testing.T, client *http.Client, baseURL string) []DriveLink {
	t.Helper()
	code, raw := driveDo(t, client, http.MethodGet, baseURL+"/api/drive/links", "")
	if code != http.StatusOK {
		t.Fatalf("list links status=%d body=%s", code, raw)
	}
	var out struct {
		Links []DriveLink `json:"links"`
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out.Links
}

// anonymous is a client with no cookies that does not follow redirects.
func anonymous() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func anonDo(t *testing.T, method, rawURL string, form url.Values) (*http.Response, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, rawURL, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := anonymous().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

// downloadLink presses 下载 (with code) and follows the ticket, returning the body.
func downloadLink(t *testing.T, baseURL string, link DriveLink, code string) (int, []byte) {
	t.Helper()
	resp, raw := anonDo(t, http.MethodPost, baseURL+link.URL, url.Values{"code": {code}})
	if resp.StatusCode != http.StatusSeeOther {
		return resp.StatusCode, []byte(raw)
	}
	resp, raw = anonDo(t, http.MethodGet, baseURL+resp.Header.Get("Location"), nil)
	return resp.StatusCode, []byte(raw)
}

func TestDriveLinkFileDownload(t *testing.T) {
	_, server, _ := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	file := uploadToDrive(t, owner, server.URL, "", "报告.txt", []byte("hello link"))

	link := createLink(t, owner, server.URL, `{"nodeId":"`+file.ID+`","expiresDays":7,"maxDownloads":2}`)
	if len(link.Token) != 32 || link.URL != "/s/"+link.Token || link.Status != "active" || link.Code != "" || link.ExpiresAt == "" {
		t.Fatalf("link = %+v", link)
	}

	// Opening the page shows the file but sends and counts nothing.
	resp, page := anonDo(t, http.MethodGet, server.URL+link.URL, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "报告.txt") || strings.Contains(page, "hello link") {
		t.Fatalf("landing status=%d page=%s", resp.StatusCode, page)
	}
	if resp.Header.Get("X-Robots-Tag") == "" || resp.Header.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("landing headers = %v", resp.Header)
	}
	for i := 0; i < 3; i++ {
		anonDo(t, http.MethodGet, server.URL+link.URL, nil)
	}
	if got := listLinks(t, owner, server.URL)[0]; got.Downloads != 0 {
		t.Fatalf("downloads after viewing = %d", got.Downloads)
	}

	for i := 0; i < 2; i++ {
		if code, body := downloadLink(t, server.URL, link, ""); code != http.StatusOK || string(body) != "hello link" {
			t.Fatalf("download %d status=%d body=%q", i, code, body)
		}
	}
	// The limit is reached: the page and the button are gone.
	if code, _ := downloadLink(t, server.URL, link, ""); code != http.StatusNotFound {
		t.Fatalf("third download status=%d, want 404", code)
	}
	if resp, _ := anonDo(t, http.MethodGet, server.URL+link.URL, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("exhausted landing status=%d", resp.StatusCode)
	}
	if got := listLinks(t, owner, server.URL)[0]; got.Downloads != 2 || got.Status != "exhausted" {
		t.Fatalf("link after downloads = %+v", got)
	}
}

func TestDriveLinkCodeTicketAndRevoke(t *testing.T) {
	_, server, _ := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	file := uploadToDrive(t, owner, server.URL, "", "secret.txt", []byte("top secret"))
	link := createLink(t, owner, server.URL, `{"nodeId":"`+file.ID+`","withCode":true}`)
	if len(link.Code) != linkCodeLength || link.ExpiresAt != "" {
		t.Fatalf("link = %+v", link)
	}

	if code, body := downloadLink(t, server.URL, link, "zzzz"); code != http.StatusForbidden || !strings.Contains(string(body), "提取码不正确") {
		t.Fatalf("wrong code status=%d body=%s", code, body)
	}
	if code, body := downloadLink(t, server.URL, link, " "+strings.ToUpper(link.Code)+" "); code != http.StatusOK || string(body) != "top secret" {
		t.Fatalf("right code status=%d body=%q", code, body)
	}

	// A tampered or expired ticket is refused.
	resp, _ := anonDo(t, http.MethodPost, server.URL+link.URL, url.Values{"code": {link.Code}})
	ticket, _ := url.Parse(resp.Header.Get("Location"))
	q := ticket.Query()
	q.Set("exp", "9999999999")
	if resp, _ := anonDo(t, http.MethodGet, server.URL+ticket.Path+"?"+q.Encode(), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("tampered ticket status=%d", resp.StatusCode)
	}

	code, _ := driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/links/"+link.ID, "")
	if code != http.StatusNoContent {
		t.Fatalf("revoke status=%d", code)
	}
	// Revoking also stops tickets already handed out.
	if resp, _ := anonDo(t, http.MethodGet, server.URL+ticket.String(), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("ticket after revoke status=%d", resp.StatusCode)
	}
	if resp, _ := anonDo(t, http.MethodGet, server.URL+link.URL, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked landing status=%d", resp.StatusCode)
	}
}

func TestDriveLinkOwnershipTrashAndExpiry(t *testing.T) {
	app, server, _ := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	upsertUser(t, owner, server.URL, "alice", "alice-pass-123", false)
	alice := loggedInClient(t, server.URL, "alice", "alice-pass-123")
	file := uploadToDrive(t, owner, server.URL, "", "a.txt", []byte("a"))

	// Only the owner can make links, even to something shared with everyone.
	driveDo(t, owner, http.MethodPatch, server.URL+"/api/drive/nodes/"+file.ID, `{"visibility":"shared"}`)
	if code, _ := driveDo(t, alice, http.MethodPost, server.URL+"/api/drive/links", `{"nodeId":"`+file.ID+`"}`); code != http.StatusNotFound {
		t.Fatalf("alice create link status=%d", code)
	}
	link := createLink(t, owner, server.URL, `{"nodeId":"`+file.ID+`"}`)
	if code, _ := driveDo(t, alice, http.MethodDelete, server.URL+"/api/drive/links/"+link.ID, ""); code != http.StatusNotFound {
		t.Fatalf("alice revoke status=%d", code)
	}
	if got := listLinks(t, alice, server.URL); len(got) != 0 {
		t.Fatalf("alice sees links %+v", got)
	}
	for _, body := range []string{`{"nodeId":"` + file.ID + `","expiresDays":-1}`, `{"nodeId":"` + file.ID + `","maxDownloads":-1}`} {
		if code, _ := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/links", body); code != http.StatusBadRequest {
			t.Fatalf("%s status=%d", body, code)
		}
	}

	// In the recycle bin the link stops working; restored, it works again.
	driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/nodes/"+file.ID, "")
	if resp, _ := anonDo(t, http.MethodGet, server.URL+link.URL, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("trashed landing status=%d", resp.StatusCode)
	}
	if got := listLinks(t, owner, server.URL)[0]; got.Status != "missing" {
		t.Fatalf("trashed link status = %q", got.Status)
	}
	driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/restore", `{"id":"`+file.ID+`"}`)
	if resp, _ := anonDo(t, http.MethodGet, server.URL+link.URL, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("restored landing status=%d", resp.StatusCode)
	}

	if _, err := app.db.Exec(`UPDATE drive_links SET expires_at = ? WHERE id = ?`, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), link.ID); err != nil {
		t.Fatal(err)
	}
	if resp, _ := anonDo(t, http.MethodGet, server.URL+link.URL, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired landing status=%d", resp.StatusCode)
	}
	if got := listLinks(t, owner, server.URL)[0]; got.Status != "expired" {
		t.Fatalf("expired link status = %q", got.Status)
	}

	// Deleting for good removes the link too.
	driveDo(t, owner, http.MethodDelete, server.URL+"/api/drive/nodes/"+file.ID+"?permanent=1", "")
	if got := listLinks(t, owner, server.URL); len(got) != 0 {
		t.Fatalf("links after purge = %+v", got)
	}
}

func TestDriveLinkFolderZip(t *testing.T) {
	_, server, _ := newTestServer(t)
	owner := loggedInClient(t, server.URL, "tester", "secret-pass")
	code, raw := driveDo(t, owner, http.MethodPost, server.URL+"/api/drive/folders", `{"parentId":"","name":"相册"}`)
	folder := mustDriveNode(t, code, raw, http.StatusCreated)
	uploadToDrive(t, owner, server.URL, folder.ID, "one.txt", []byte("1"))
	uploadToDrive(t, owner, server.URL, folder.ID, "two.txt", []byte("22"))
	link := createLink(t, owner, server.URL, `{"nodeId":"`+folder.ID+`"}`)

	resp, page := anonDo(t, http.MethodGet, server.URL+link.URL, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "2 个文件") || !strings.Contains(page, ".zip") {
		t.Fatalf("folder landing status=%d page=%s", resp.StatusCode, page)
	}
	status, body := downloadLink(t, server.URL, link, "")
	if status != http.StatusOK {
		t.Fatalf("folder download status=%d", status)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "相册/,相册/one.txt,相册/two.txt" {
		t.Fatalf("zip entries = %v", names)
	}
}

func TestDriveLinkGuessingIsLimited(t *testing.T) {
	_, server, _ := newTestServer(t)
	for i := 0; i < limitPerIP; i++ {
		if resp, _ := anonDo(t, http.MethodGet, server.URL+"/s/"+randomID(), nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("guess %d status=%d", i, resp.StatusCode)
		}
	}
	if resp, _ := anonDo(t, http.MethodGet, server.URL+"/s/"+randomID(), nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("after %d guesses status=%d, want 429", limitPerIP, resp.StatusCode)
	}
}
