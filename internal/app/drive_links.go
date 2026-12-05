package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"math"
	"math/big"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Public links (外链) let someone without an account download one drive file, or a folder
// as a .zip. A link is /s/<token>, where the token is 128 random bits, so links cannot be
// found by guessing; what can leak is the link itself, which is why links can expire, be
// limited to a number of downloads, need a 提取码, and be revoked at any time.
//
//	GET  /s/TOKEN       landing page: name, size, sharer, a 下载 button (and the 提取码 field)
//	POST /s/TOKEN       checks the code, counts a download, redirects to a short-lived ticket
//	GET  /s/TOKEN/get?exp=…&sig=…   the file itself (Range works), or the folder as a .zip
//
// Opening the page never counts or sends anything, so chat apps and mail scanners that fetch
// a link to preview it do not use up its downloads. Every way a link can be unusable (never
// existed, revoked, expired, used up, file deleted) answers with the same 404 page, and those
// answers and wrong codes count against the client IP in linkLimit.

const (
	linkCodeAlphabet   = "abcdefghjkmnpqrstuvwxyz23456789" // no 0/o, 1/l/i
	linkCodeLength     = 4
	linkTicketLifetime = 12 * time.Hour
	maxLinkDays        = 365
	maxLinkDownloads   = 100000
)

type DriveLink struct {
	ID        string `json:"id"`
	Token     string `json:"token"`
	URL       string `json:"url"`
	NodeID    string `json:"nodeId"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Size      int64  `json:"size"`
	Location  string `json:"location"`
	Code      string `json:"code"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	// MaxDownloads 0 is unlimited.
	MaxDownloads int64     `json:"maxDownloads"`
	Downloads    int64     `json:"downloads"`
	CreatedAt    time.Time `json:"createdAt"`
	// Status is "active", "expired", "exhausted" (downloads used up) or "missing" (file deleted).
	Status string `json:"status"`
}

type linkRecord struct {
	id, token, owner, nodeID, code, expiresAt string
	maxDownloads, downloads                   int64
	createdAt                                 time.Time
}

const linkColumns = `id, token, owner, node_id, code, expires_at, max_downloads, downloads, created_at`

func scanLink(row rowScanner) (linkRecord, error) {
	var l linkRecord
	var createdAt string
	if err := row.Scan(&l.id, &l.token, &l.owner, &l.nodeID, &l.code, &l.expiresAt, &l.maxDownloads, &l.downloads, &createdAt); err != nil {
		return linkRecord{}, err
	}
	l.createdAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	return l, nil
}

func (l linkRecord) expired(now time.Time) bool {
	if l.expiresAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, l.expiresAt)
	return err != nil || !now.Before(t)
}

func (l linkRecord) exhausted() bool {
	return l.maxDownloads > 0 && l.downloads >= l.maxDownloads
}

// linkNodeLocked is the node a link points to, if it still exists outside the recycle bin
// and still belongs to the link's owner.
func (a *App) linkNodeLocked(l linkRecord) ([]DriveNode, error) {
	chain, err := a.driveChainLocked(l.nodeID)
	if err != nil {
		return nil, errDriveNotFound
	}
	if chainTrashed(chain) || chain[len(chain)-1].Owner != l.owner {
		return nil, errDriveNotFound
	}
	return chain, nil
}

func (a *App) describeLinkLocked(l linkRecord, now time.Time) DriveLink {
	out := DriveLink{
		ID: l.id, Token: l.token, URL: "/s/" + l.token, NodeID: l.nodeID, Code: l.code, ExpiresAt: l.expiresAt,
		MaxDownloads: l.maxDownloads, Downloads: l.downloads, CreatedAt: l.createdAt, Status: "active",
	}
	chain, err := a.linkNodeLocked(l)
	if err != nil {
		out.Status = "missing"
		return out
	}
	node := chain[len(chain)-1]
	out.Name, out.Kind, out.Size = node.Name, node.Kind, node.Size
	out.Location = chainLocation(chain[:len(chain)-1])
	switch {
	case l.expired(now):
		out.Status = "expired"
	case l.exhausted():
		out.Status = "exhausted"
	}
	return out
}

func (a *App) handleDriveLinks(w http.ResponseWriter, r *http.Request, user authUser, id string) {
	switch {
	case id == "" && r.Method == http.MethodGet:
		a.listDriveLinks(w, r, user)
	case id == "" && r.Method == http.MethodPost:
		a.createDriveLink(w, r, user)
	case id != "" && r.Method == http.MethodDelete:
		a.deleteDriveLink(w, user, id)
	case id == "":
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	default:
		methodNotAllowed(w, http.MethodDelete)
	}
}

func (a *App) listDriveLinks(w http.ResponseWriter, r *http.Request, user authUser) {
	query := `SELECT ` + linkColumns + ` FROM drive_links WHERE owner = ?`
	args := []any{user.Username}
	if node := strings.TrimSpace(r.URL.Query().Get("node")); node != "" {
		query += ` AND node_id = ?`
		args = append(args, node)
	}
	query += ` ORDER BY created_at DESC`
	a.mu.RLock()
	defer a.mu.RUnlock()
	rows, err := a.db.Query(query, args...)
	if err != nil {
		writeDriveError(w, err)
		return
	}
	var records []linkRecord
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			rows.Close()
			writeDriveError(w, err)
			return
		}
		records = append(records, l)
	}
	rows.Close()
	now := time.Now().UTC()
	links := make([]DriveLink, 0, len(records))
	for _, l := range records {
		links = append(links, a.describeLinkLocked(l, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": links})
}

func (a *App) createDriveLink(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		NodeID       string `json:"nodeId"`
		ExpiresDays  int    `json:"expiresDays"`
		MaxDownloads int64  `json:"maxDownloads"`
		WithCode     bool   `json:"withCode"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	if body.ExpiresDays < 0 || body.ExpiresDays > maxLinkDays {
		writeDriveError(w, newBadItemRequest(fmt.Sprintf("有效期需在 0-%d 天之间", maxLinkDays)))
		return
	}
	if body.MaxDownloads < 0 || body.MaxDownloads > maxLinkDownloads {
		writeDriveError(w, newBadItemRequest("下载次数上限无效"))
		return
	}
	now := time.Now().UTC()
	l := linkRecord{id: randomID(), token: randomID(), owner: user.Username, nodeID: body.NodeID, maxDownloads: body.MaxDownloads, createdAt: now}
	if body.ExpiresDays > 0 {
		l.expiresAt = now.Add(time.Duration(body.ExpiresDays) * 24 * time.Hour).Format(time.RFC3339Nano)
	}
	if body.WithCode {
		l.code = randomLinkCode()
	}
	a.mu.Lock()
	link, err := func() (DriveLink, error) {
		if !isUploadID(body.NodeID) {
			return DriveLink{}, errDriveNotFound
		}
		if _, err := a.linkNodeLocked(l); err != nil {
			return DriveLink{}, err
		}
		if _, err := a.db.Exec(`INSERT INTO drive_links (`+linkColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
			l.id, l.token, l.owner, l.nodeID, l.code, l.expiresAt, l.maxDownloads, now.Format(time.RFC3339Nano)); err != nil {
			return DriveLink{}, err
		}
		return a.describeLinkLocked(l, now), nil
	}()
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, link)
}

func (a *App) deleteDriveLink(w http.ResponseWriter, user authUser, id string) {
	a.mu.Lock()
	res, err := a.db.Exec(`DELETE FROM drive_links WHERE id = ? AND owner = ?`, id, user.Username)
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	if count, _ := res.RowsAffected(); count == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "外链不存在"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func randomLinkCode() string {
	var b strings.Builder
	limit := big.NewInt(int64(len(linkCodeAlphabet)))
	for i := 0; i < linkCodeLength; i++ {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic(err)
		}
		b.WriteByte(linkCodeAlphabet[n.Int64()])
	}
	return b.String()
}

// ---- public side ----

func (a *App) handlePublicLink(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")

	token, sub, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/s/"), "/")
	ip := clientIP(r)
	if a.linkLimit.blocked(ip, token) {
		w.Header().Set("Retry-After", "900")
		renderLinkPage(w, http.StatusTooManyRequests, linkPage{Message: "尝试次数过多，请 15 分钟后再试"})
		return
	}
	if !isUploadID(token) {
		a.linkNotFound(w, ip, token)
		return
	}
	switch {
	case sub == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		a.showLink(w, ip, token, "", http.StatusOK)
	case sub == "" && r.Method == http.MethodPost:
		a.unlockLink(w, r, ip, token)
	case sub == "get" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		a.serveLinkTicket(w, r, ip, token)
	case sub == "" || sub == "get":
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	default:
		a.linkNotFound(w, ip, token)
	}
}

func (a *App) linkNotFound(w http.ResponseWriter, ip, token string) {
	a.linkLimit.fail(ip, token)
	renderLinkPage(w, http.StatusNotFound, linkPage{Message: "链接不存在或已失效"})
}

// resolveLink loads a usable link and its node; any reason it is unusable is errDriveNotFound.
// Used-up links still resolve, so a ticket handed out for the last download keeps working.
func (a *App) resolveLink(token string) (linkRecord, DriveNode, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	l, err := scanLink(a.db.QueryRow(`SELECT `+linkColumns+` FROM drive_links WHERE token = ?`, token))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = errDriveNotFound
		}
		return linkRecord{}, DriveNode{}, err
	}
	if l.expired(time.Now()) {
		return linkRecord{}, DriveNode{}, errDriveNotFound
	}
	chain, err := a.linkNodeLocked(l)
	if err != nil {
		return linkRecord{}, DriveNode{}, err
	}
	node := chain[len(chain)-1]
	if node.Kind == driveFolder {
		stats := []DriveNode{node}
		if err := a.fillDriveFolderStatsLocked(stats); err != nil {
			return linkRecord{}, DriveNode{}, err
		}
		node = stats[0]
	}
	return l, node, nil
}

func (a *App) showLink(w http.ResponseWriter, ip, token, errorText string, status int) {
	l, node, err := a.resolveLink(token)
	if err != nil || l.exhausted() {
		a.linkNotFound(w, ip, token)
		return
	}
	page := linkPage{Token: token, Name: node.Name, Folder: node.Kind == driveFolder, Owner: l.owner, NeedsCode: l.code != "", Error: errorText}
	if page.Folder {
		var files, bytes int64
		if node.FileCount != nil {
			files, bytes = *node.FileCount, *node.TotalSize
		}
		page.Detail = fmt.Sprintf("文件夹 · %d 个文件 · %s", files, humanSize(bytes))
	} else {
		page.Detail = humanSize(node.Size)
	}
	page.Expiry = "永久有效"
	if l.expiresAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, l.expiresAt); err == nil {
			page.Expiry = remainingText(time.Until(t))
		}
	}
	if l.maxDownloads > 0 {
		page.Remaining = fmt.Sprintf("还可下载 %d 次", l.maxDownloads-l.downloads)
	}
	renderLinkPage(w, status, page)
}

func (a *App) unlockLink(w http.ResponseWriter, r *http.Request, ip, token string) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	_ = r.ParseForm()
	l, _, err := a.resolveLink(token)
	if err != nil || l.exhausted() {
		a.linkNotFound(w, ip, token)
		return
	}
	if l.code != "" {
		given := strings.ToLower(strings.TrimSpace(r.PostForm.Get("code")))
		if subtle.ConstantTimeCompare([]byte(given), []byte(l.code)) != 1 {
			a.linkLimit.fail(ip, token)
			a.showLink(w, ip, token, "提取码不正确", http.StatusForbidden)
			return
		}
	}
	a.mu.Lock()
	res, err := a.db.Exec(`UPDATE drive_links SET downloads = downloads + 1 WHERE id = ? AND (max_downloads = 0 OR downloads < max_downloads)`, l.id)
	a.mu.Unlock()
	if err != nil {
		renderLinkPage(w, http.StatusInternalServerError, linkPage{Message: "下载失败，请稍后再试"})
		return
	}
	if count, _ := res.RowsAffected(); count == 0 {
		a.linkNotFound(w, ip, token)
		return
	}
	exp := strconv.FormatInt(time.Now().Add(linkTicketLifetime).Unix(), 10)
	http.Redirect(w, r, "/s/"+token+"/get?exp="+exp+"&sig="+a.linkTicketSig(token, exp), http.StatusSeeOther)
}

func (a *App) linkTicketSig(token, exp string) string {
	mac := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	mac.Write([]byte("drive-link|" + token + "|" + exp))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *App) serveLinkTicket(w http.ResponseWriter, r *http.Request, ip, token string) {
	exp := r.URL.Query().Get("exp")
	expUnix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || time.Now().Unix() > expUnix || !hmac.Equal([]byte(r.URL.Query().Get("sig")), []byte(a.linkTicketSig(token, exp))) {
		a.linkNotFound(w, ip, token)
		return
	}
	_, node, err := a.resolveLink(token)
	if err != nil {
		a.linkNotFound(w, ip, token)
		return
	}
	if node.Kind == driveFolder {
		a.mu.RLock()
		entries, err := a.zipEntriesLocked(node.ID)
		a.mu.RUnlock()
		if err != nil {
			renderLinkPage(w, http.StatusInternalServerError, linkPage{Message: "下载失败，请稍后再试"})
			return
		}
		a.writeDriveZip(w, node.Name, entries)
		return
	}
	attachment := Attachment{Name: node.Name, StoredName: node.StoredName, Size: node.Size, MimeType: node.MimeType}
	serveAttachment(w, r, attachment, filepath.Join(a.driveDir(), node.StoredName))
}

func humanSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	}
}

func remainingText(d time.Duration) string {
	switch {
	case d > 24*time.Hour:
		return fmt.Sprintf("%d 天后过期", int(math.Ceil(d.Hours()/24)))
	case d > time.Hour:
		return fmt.Sprintf("%d 小时后过期", int(math.Ceil(d.Hours())))
	default:
		return "1 小时内过期"
	}
}

type linkPage struct {
	Token, Name, Detail, Owner, Expiry, Remaining, Error string
	Folder, NeedsCode                                    bool
	// Message alone (no Name) renders an error page.
	Message string
}

// The page loads nothing from anywhere (CSP default-src 'none'), so opening it tells no
// third party about the link.
func renderLinkPage(w http.ResponseWriter, status int, page linkPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = linkPageTemplate.Execute(w, page)
}

var linkPageTemplate = template.Must(template.New("link").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<meta name="referrer" content="no-referrer">
<title>文件分享</title>
<style>
:root { color-scheme: light dark; --bg: #efe5cf; --card: #fbf6ea; --text: #3b3226; --muted: #7d705d; --accent: #a5532e; --line: #dccfb4; --error: #b3261e; }
@media (prefers-color-scheme: dark) { :root { --bg: #1c1a17; --card: #26231f; --text: #ece4d6; --muted: #a59a88; --accent: #e08a5f; --line: #3a352e; --error: #f2b8b5; } }
* { box-sizing: border-box; }
body { margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 16px; background: var(--bg); color: var(--text); font: 16px/1.5 -apple-system, BlinkMacSystemFont, "PingFang SC", "Microsoft YaHei", sans-serif; }
main { width: 100%; max-width: 420px; background: var(--card); border: 1px solid var(--line); border-radius: 16px; padding: 28px 24px; text-align: center; }
.icon { font-size: 44px; line-height: 1; }
h1 { font-size: 19px; margin: 14px 0 6px; word-break: break-all; }
p { margin: 4px 0; }
.meta { color: var(--muted); font-size: 14px; }
.error { color: var(--error); margin-top: 14px; }
form { margin-top: 20px; display: grid; gap: 12px; }
input { font: inherit; padding: 10px 12px; border-radius: 10px; border: 1px solid var(--line); background: transparent; color: inherit; text-align: center; letter-spacing: 0.2em; }
button { font: inherit; font-weight: 600; padding: 12px; border: 0; border-radius: 10px; background: var(--accent); color: #fff; cursor: pointer; }
</style>
</head>
<body>
<main>
{{if .Name}}
<div class="icon">{{if .Folder}}📁{{else}}📄{{end}}</div>
<h1>{{.Name}}</h1>
<p class="meta">{{.Detail}}</p>
<p class="meta">{{.Owner}} 分享 · {{.Expiry}}{{if .Remaining}} · {{.Remaining}}{{end}}</p>
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
<form method="post" action="/s/{{.Token}}">
{{if .NeedsCode}}<input name="code" placeholder="请输入提取码" maxlength="16" autocomplete="off" autocapitalize="none" spellcheck="false" required autofocus>{{end}}
<button type="submit">{{if .Folder}}打包下载（.zip）{{else}}下载{{end}}</button>
</form>
{{else}}
<div class="icon">🔗</div>
<h1>{{.Message}}</h1>
<p class="meta">请向分享者确认链接是否正确</p>
{{end}}
</main>
</body>
</html>
`))
