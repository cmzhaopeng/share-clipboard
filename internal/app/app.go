package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

const (
	cookieName         = "shared_clipboard_session"
	maxMessageLength   = 20000
	maxAttachmentBytes = 50 << 20
	sessionLifetime    = 365 * 24 * time.Hour
	visibilityShared   = "shared"
	visibilityPrivate  = "private"
	sourceWeb          = "web"
	sourceAPI          = "api"
)

type App struct {
	cfg    Config
	mux    *http.ServeMux
	mu     sync.RWMutex
	db     *sql.DB
	events *eventHub
	limit  loginLimiter
	// linkLimit counts unknown share links and wrong 提取码 per client IP and per link.
	linkLimit loginLimiter

	uploadLocks uploadLocks

	// diskFree reports the free bytes of the file system holding a path; tests replace it.
	diskFree func(path string) (int64, bool)
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type sessionResponse struct {
	Authenticated          bool   `json:"authenticated"`
	Username               string `json:"username,omitempty"`
	IsAdmin                bool   `json:"isAdmin"`
	BootstrapAdminUsername string `json:"bootstrapAdminUsername,omitempty"`
}

type userUpsertRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	IsAdmin  bool   `json:"isAdmin"`
}

type changePasswordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

type itemAccessScope struct {
	Visibility string `json:"visibility"`
}

type authUser struct {
	Username string
	IsAdmin  bool
	Version  string
	// TokenName is set when the request was authenticated with an API token.
	TokenName string
	ViaToken  bool
}

type authSession struct {
	Username  string
	Version   string
	ExpiresAt time.Time
}

type requestError struct {
	msg string
}

func (e *requestError) Error() string {
	return e.msg
}

func (e *requestError) Is(target error) bool {
	return target == errBadItemRequest
}

func newBadItemRequest(msg string) error {
	return &requestError{msg: msg}
}

func New(cfg Config) (*App, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("data dir is required")
	}
	if strings.TrimSpace(cfg.BootstrapAdminUsername) == "" || strings.TrimSpace(cfg.BootstrapAdminPassword) == "" || strings.TrimSpace(cfg.SessionSecret) == "" {
		return nil, errors.New("bootstrap admin username, bootstrap admin password, and session secret are required")
	}
	if strings.TrimSpace(cfg.PublicBaseURL) == "" && !cfg.AllowInsecureHTTP {
		return nil, errors.New("public base URL is required when insecure HTTP is disabled")
	}
	if strings.TrimSpace(cfg.PublicBaseURL) != "" {
		parsed, err := url.Parse(cfg.PublicBaseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, errors.New("public base URL must be a valid absolute URL")
		}
		if parsed.Scheme != "https" && !cfg.AllowInsecureHTTP {
			return nil, errors.New("public base URL must use https unless insecure HTTP is explicitly allowed")
		}
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "files"), 0o700); err != nil {
		return nil, fmt.Errorf("create files dir: %w", err)
	}
	dbPath := filepath.Join(cfg.DataDir, "clipboard.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	application := &App{cfg: cfg, mux: http.NewServeMux(), db: db, events: newEventHub(), diskFree: diskFree}
	if err := application.initDatabase(); err != nil {
		_ = db.Close()
		return nil, err
	}
	application.purgeExpiredDriveTrash()
	application.routes()
	return application, nil
}

func (a *App) Handler() http.Handler {
	return a.mux
}

func (a *App) routes() {
	a.mux.HandleFunc("/api/login", a.handleLogin)
	a.mux.HandleFunc("/api/logout", a.handleLogout)
	a.mux.HandleFunc("/api/session", a.handleSession)
	// Account management needs a browser session; API tokens only reach the clipboard endpoints below.
	a.mux.HandleFunc("/api/users/change-password", sessionOnly(a.requireAuth(a.handleChangePassword)))
	a.mux.HandleFunc("/api/users", sessionOnly(a.requireAuth(a.handleUsers)))
	a.mux.HandleFunc("/api/users/", sessionOnly(a.requireAuth(a.handleUserByUsername)))
	a.mux.HandleFunc("/api/items", a.requireAuth(a.handleItems))
	a.mux.HandleFunc("/api/items/", a.requireAuth(a.handleItemByID))
	a.mux.HandleFunc("/api/uploads", a.requireAuth(a.handleUploads))
	a.mux.HandleFunc("/api/uploads/", a.requireAuth(a.handleUploads))
	a.mux.HandleFunc("/api/drive/", a.requireAuth(a.handleDrive))
	a.mux.HandleFunc("/api/files/", a.requireAuth(a.handleFileDownload))
	a.mux.HandleFunc("/api/previews/", a.requireAuth(a.handleImagePreview))
	a.mux.HandleFunc("/api/events", a.handleEvents)
	a.mux.HandleFunc("/api/latest", a.handleLatest)
	a.mux.HandleFunc("/api/tokens", a.handleTokens)
	a.mux.HandleFunc("/api/tokens/", a.handleTokens)
	// Public share links: no login, see drive_links.go.
	a.mux.HandleFunc("/s/", a.handlePublicLink)
	a.mux.Handle("/", a.frontendHandler())
}

func (a *App) frontendHandler() http.Handler {
	if strings.TrimSpace(a.cfg.StaticDir) != "" {
		if _, err := os.Stat(filepath.Join(a.cfg.StaticDir, "index.html")); err == nil {
			fs := http.FileServer(http.Dir(a.cfg.StaticDir))
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/") {
					http.NotFound(w, r)
					return
				}
				// Built assets have content hashes in their names and never change; everything else
				// (index.html above all) must be revalidated, or home-screen web apps on iOS keep
				// running an old release for hours after a deploy.
				if strings.HasPrefix(r.URL.Path, "/assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				path := filepath.Join(a.cfg.StaticDir, filepath.Clean(r.URL.Path))
				if stat, err := os.Stat(path); err == nil && !stat.IsDir() {
					fs.ServeHTTP(w, r)
					return
				}
				http.ServeFile(w, r, filepath.Join(a.cfg.StaticDir, "index.html"))
			})
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Shared Clipboard</title></head><body><div style="font-family:sans-serif;padding:24px">Frontend not built. Run <code>npm run build</code> in <code>web/</code>.</div></body></html>`)
	})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	username := strings.TrimSpace(req.Username)
	ip := clientIP(r)
	if a.limit.blocked(ip, username) {
		tooManyAttempts(w)
		return
	}
	ok, err := a.checkPassword(username, req.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "login failed"})
		return
	}
	if !ok {
		a.limit.fail(ip, username)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}
	user, err := a.lookupAuthUser(username)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "login failed"})
		return
	}
	sessionValue, expiresAt, err := a.createSession(user.Username, user.Version)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "login failed"})
		return
	}
	cookie := &http.Cookie{
		Name:     cookieName,
		Value:    sessionValue,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.cfg.CookieSecure,
	}
	http.SetCookie(w, cookie)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if cookie, err := r.Cookie(cookieName); err == nil && cookie.Value != "" {
		_ = a.deleteSession(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.cfg.CookieSecure,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, sessionResponse{Authenticated: false, BootstrapAdminUsername: strings.TrimSpace(a.cfg.BootstrapAdminUsername)})
		return
	}
	writeJSON(w, http.StatusOK, sessionResponse{Authenticated: true, Username: user.Username, IsAdmin: user.IsAdmin, BootstrapAdminUsername: strings.TrimSpace(a.cfg.BootstrapAdminUsername)})
}

func (a *App) handleUsers(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok || !user.IsAdmin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin permission required"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		users, err := a.listUsers()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list users failed"})
			return
		}
		writeJSON(w, http.StatusOK, users)
	case http.MethodPost:
		var req userUpsertRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(req.Username) == "" || strings.TrimSpace(req.Password) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username and password are required"})
			return
		}
		if err := a.upsertUser(req.Username, req.Password, req.IsAdmin); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save user failed"})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"username": req.Username})
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (a *App) handleUserByUsername(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok || !user.IsAdmin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin permission required"})
		return
	}
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, http.MethodDelete)
		return
	}
	username := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/users/"))
	if username == "" || strings.Contains(username, "/") {
		http.NotFound(w, r)
		return
	}
	if err := a.deleteUser(username); err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			http.NotFound(w, r)
		case errors.Is(err, errBadUserRequest):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete user failed"})
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	var req changePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if strings.TrimSpace(req.CurrentPassword) == "" || strings.TrimSpace(req.NewPassword) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "current password and new password are required"})
		return
	}
	ip := clientIP(r)
	if a.limit.blocked(ip, user.Username) {
		tooManyAttempts(w)
		return
	}
	ok, err := a.checkPassword(user.Username, req.CurrentPassword)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "change password failed"})
		return
	}
	if !ok {
		a.limit.fail(ip, user.Username)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "current password is incorrect"})
		return
	}
	if err := a.changeOwnPassword(user.Username, req.NewPassword); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errBadUserRequest) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if cookie, err := r.Cookie(cookieName); err == nil && cookie.Value != "" {
		_ = a.deleteSession(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.cfg.CookieSecure,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleItems(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	switch r.Method {
	case http.MethodGet:
		user, ok := a.authenticatedUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		items, err := a.listItemsForUser(user)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load items failed"})
			return
		}
		writeJSON(w, http.StatusOK, items)
	case http.MethodPost:
		user, _ := a.authenticatedUser(r)
		item, err := a.createItem(r.Context(), user, r)
		if err != nil {
			log.Printf("create item rejected for %s: %v [%s]", user.Username, err, describeForm(r))
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, errPayloadTooLarge):
				status = http.StatusRequestEntityTooLarge
			case errors.Is(err, errBadItemRequest):
				status = http.StatusBadRequest
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		a.events.publish("item.created", item)
		writeJSON(w, http.StatusCreated, item)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (a *App) handleItemByID(w http.ResponseWriter, r *http.Request) {
	if err := a.enforceOrigin(r); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	if r.Method != http.MethodDelete && r.Method != http.MethodPatch {
		methodNotAllowed(w, http.MethodDelete, http.MethodPatch)
		return
	}
	itemID := strings.TrimPrefix(r.URL.Path, "/api/items/")
	if itemID == "" || strings.Contains(itemID, "/") {
		http.NotFound(w, r)
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	if r.Method == http.MethodPatch {
		a.handleUpdateItem(w, r, itemID, user)
		return
	}
	deleted, err := a.deleteItem(itemID, user)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, errPermissionDenied) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "permission denied"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete failed"})
		return
	}
	a.events.publish("item.deleted", deleted)
	w.WriteHeader(http.StatusNoContent)
}

// handleUpdateItem changes an item's visibility. Only the item's author may do so:
// an admin can delete anyone's item but not reshare someone else's private content.
func (a *App) handleUpdateItem(w http.ResponseWriter, r *http.Request, itemID string, user authUser) {
	var body struct {
		Visibility string `json:"visibility"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if strings.TrimSpace(body.Visibility) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "visibility is required"})
		return
	}
	visibility, err := normalizeVisibility(body.Visibility)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	before, after, err := a.setItemVisibility(itemID, user, visibility)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			http.NotFound(w, r)
		case errors.Is(err, errPermissionDenied):
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "only the author can change visibility"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "update failed"})
		}
		return
	}
	if before.Visibility != after.Visibility {
		// Notify everyone who could see it before or can see it now, so viewers losing access drop it too.
		a.events.publishChange("item.updated", before, after)
	}
	writeJSON(w, http.StatusOK, after)
}

func (a *App) setItemVisibility(id string, requester authUser, visibility string) (Item, Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	item, err := a.getItemByIDLocked(id)
	if err != nil {
		return Item{}, Item{}, err
	}
	// Hide other users' private items from non-admins rather than revealing they exist.
	if !canAccessItem(requester, item) {
		return Item{}, Item{}, os.ErrNotExist
	}
	if item.CreatedBy != requester.Username {
		return Item{}, Item{}, errPermissionDenied
	}
	before := item
	if item.Visibility == visibility {
		return before, item, nil
	}
	if _, err := a.db.Exec(`UPDATE items SET visibility = ? WHERE id = ?`, visibility, id); err != nil {
		return Item{}, Item{}, err
	}
	item.Visibility = visibility
	return before, item, nil
}

func (a *App) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	attachment, filePath, found := a.lookupAttachment(strings.TrimPrefix(r.URL.Path, "/api/files/"), user)
	if !found {
		http.NotFound(w, r)
		return
	}
	serveAttachment(w, r, attachment, filePath)
}

// serveAttachment sends a stored file as a download, or inline (?inline=1) for passive types.
func serveAttachment(w http.ResponseWriter, r *http.Request, attachment Attachment, filePath string) {
	contentType := "application/octet-stream"
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" {
		inlineType, ok := inlineContentType(attachment.MimeType)
		if !ok {
			http.NotFound(w, r)
			return
		}
		contentType = inlineType
		disposition = "inline"
		if !strings.HasPrefix(inlineType, "application/pdf") {
			// Rendered directly by the browser on our origin: forbid scripts and any other active content.
			w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", contentDisposition(disposition, attachment.Name))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeFile(w, r, filePath)
}

func (a *App) handleImagePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	user, ok := a.authenticatedUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	attachment, filePath, found := a.lookupAttachment(strings.TrimPrefix(r.URL.Path, "/api/previews/"), user)
	if !found {
		http.NotFound(w, r)
		return
	}
	servePreview(w, r, attachment, filePath)
}

func servePreview(w http.ResponseWriter, r *http.Request, attachment Attachment, filePath string) {
	if !isSafePreviewMimeType(attachment.MimeType) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", attachment.MimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", contentDisposition("inline", attachment.Name))
	http.ServeFile(w, r, filePath)
}

var (
	errPayloadTooLarge  = errors.New("attachment exceeds 50MB limit")
	errBadItemRequest   = errors.New("bad item request")
	errBadUserRequest   = errors.New("bad user request")
	errPermissionDenied = errors.New("permission denied")
)

func (a *App) createItem(ctx context.Context, user authUser, r *http.Request) (_ Item, err error) {
	r.Body = http.MaxBytesReader(nil, r.Body, maxAttachmentBytes*20)
	// Browsers send multipart; iOS Shortcuts and scripts may also send JSON or a urlencoded form.
	var message, rawVisibility string
	var files []*multipart.FileHeader
	// uploadIDs reference finished resumable uploads (see uploads.go).
	var uploadIDs []string
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		var body struct {
			Message    string   `json:"message"`
			Visibility string   `json:"visibility"`
			Uploads    []string `json:"uploads"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "request body too large") {
				return Item{}, errPayloadTooLarge
			}
			return Item{}, newBadItemRequest("invalid json")
		}
		message, rawVisibility, uploadIDs = body.Message, body.Visibility, body.Uploads
	default:
		if err := r.ParseMultipartForm(maxAttachmentBytes); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			if strings.Contains(strings.ToLower(err.Error()), "request body too large") {
				return Item{}, errPayloadTooLarge
			}
			return Item{}, newBadItemRequest(fmt.Sprintf("parse form: %v", err))
		}
		message, rawVisibility = formValueLoose(r.Form, "message"), formValueLoose(r.Form, "visibility")
		if r.MultipartForm != nil {
			files = formFilesLoose(r.MultipartForm.File, "attachments")
		}
		uploadIDs = r.Form["uploads"]
	}
	message = strings.TrimSpace(message)
	if len(uploadIDs) > maxItemUploads {
		return Item{}, newBadItemRequest(fmt.Sprintf("too many files; at most %d per item", maxItemUploads))
	}
	if message == "" && len(files) == 0 && len(uploadIDs) == 0 {
		return Item{}, newBadItemRequest("message or attachment is required")
	}
	if len(message) > maxMessageLength {
		return Item{}, newBadItemRequest(fmt.Sprintf("message exceeds %d characters", maxMessageLength))
	}
	// Uploads from API tokens (Shortcuts, scripts) default to private; the author can share them from the web UI.
	if strings.TrimSpace(rawVisibility) == "" {
		if user.ViaToken {
			rawVisibility = visibilityPrivate
		}
	}
	visibility, err := normalizeVisibility(rawVisibility)
	if err != nil {
		return Item{}, err
	}
	item := Item{ID: randomID(), Message: message, CreatedAt: time.Now().UTC(), CreatedBy: user.Username, Visibility: visibility, Source: sourceWeb, Attachments: []Attachment{}}
	if user.ViaToken {
		item.Source, item.SourceName = sourceAPI, user.TokenName
	}
	itemDir := filepath.Join(a.cfg.DataDir, "files", item.ID)
	cleanupPaths := []string{itemDir}
	committed := false
	defer func() {
		if err != nil && !committed {
			cleanupFiles(cleanupPaths)
		}
	}()
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return Item{}, fmt.Errorf("mkdir item dir: %w", err)
	}
	for _, header := range files {
		if header.Size > maxAttachmentBytes {
			return Item{}, errPayloadTooLarge
		}
		file, err := header.Open()
		if err != nil {
			return Item{}, fmt.Errorf("open upload: %w", err)
		}
		defer file.Close()
		storedName := randomID() + filepath.Ext(header.Filename)
		targetPath := filepath.Join(itemDir, storedName)
		target, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return Item{}, fmt.Errorf("create target: %w", err)
		}
		written, copyErr := io.Copy(target, io.LimitReader(file, maxAttachmentBytes+1))
		closeErr := target.Close()
		if copyErr != nil {
			return Item{}, fmt.Errorf("save attachment: %w", copyErr)
		}
		if closeErr != nil {
			return Item{}, fmt.Errorf("close attachment: %w", closeErr)
		}
		if written > maxAttachmentBytes {
			_ = os.Remove(targetPath)
			return Item{}, errPayloadTooLarge
		}
		attachment, finalPath := finishAttachment(item.ID, targetPath, header.Filename, header.Header.Get("Content-Type"), written)
		item.Attachments = append(item.Attachments, attachment)
		cleanupPaths = append(cleanupPaths, finalPath)
	}
	var claimed []string
	for _, id := range uploadIDs {
		record, targetPath, written, err := a.claimUpload(id, user, itemDir)
		if err != nil {
			return Item{}, err
		}
		attachment, finalPath := finishAttachment(item.ID, targetPath, record.Name, record.MimeType, written)
		item.Attachments = append(item.Attachments, attachment)
		cleanupPaths = append(cleanupPaths, finalPath)
		claimed = append(claimed, record.ID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return Item{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO items (id, message, created_at, created_by, visibility, source, source_name) VALUES (?, ?, ?, ?, ?, ?, ?)`, item.ID, item.Message, item.CreatedAt.Format(time.RFC3339Nano), item.CreatedBy, item.Visibility, item.Source, item.SourceName); err != nil {
		_ = tx.Rollback()
		return Item{}, err
	}
	for _, attachment := range item.Attachments {
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments (item_id, stored_name, name, size, mime_type) VALUES (?, ?, ?, ?, ?)`, item.ID, attachment.StoredName, attachment.Name, attachment.Size, attachment.MimeType); err != nil {
			_ = tx.Rollback()
			return Item{}, err
		}
	}
	for _, id := range claimed {
		// An upload can back only one item: a concurrent request that already claimed it wins.
		res, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, id)
		if err != nil {
			_ = tx.Rollback()
			return Item{}, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			_ = tx.Rollback()
			return Item{}, newBadItemRequest("upload already used: " + id)
		}
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	committed = true
	for _, id := range claimed {
		_ = os.Remove(a.uploadPartPath(id))
		a.uploadLocks.forget(id)
	}
	return item, nil
}

// finishAttachment detects the type of a file saved at targetPath inside the item's
// directory, converts HEIC to JPEG when possible, and describes the result.
func finishAttachment(itemID, targetPath, fileName, declaredType string, written int64) (Attachment, string) {
	storedName := filepath.Base(targetPath)
	mimeType := detectMimeType(declaredType, fileName, targetPath)
	displayName := fileName
	if isHEIC(mimeType, fileName) {
		if jpg, ok := convertHEICToJPEG(targetPath); ok {
			if info, statErr := os.Stat(jpg); statErr == nil {
				_ = os.Remove(targetPath)
				targetPath, storedName, written = jpg, filepath.Base(jpg), info.Size()
				mimeType, displayName = "image/jpeg", jpegName(fileName)
			} else {
				_ = os.Remove(jpg)
			}
		}
	}
	return Attachment{
		Name:       displayName,
		StoredName: storedName,
		Size:       written,
		MimeType:   mimeType,
		URL:        "/api/files/" + itemID + "/" + storedName,
		PreviewURL: previewURL(itemID, storedName, mimeType),
		InlineURL:  inlineURL(itemID, storedName, mimeType),
	}, targetPath
}

func (a *App) deleteItem(id string, requester authUser) (Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	item, err := a.getItemByIDLocked(id)
	if err != nil {
		return Item{}, err
	}
	if !requester.IsAdmin && item.CreatedBy != requester.Username {
		return Item{}, errPermissionDenied
	}
	filesPath := filepath.Join(a.cfg.DataDir, "files", id)
	trashPath := filepath.Join(a.cfg.DataDir, ".trash", id+"-"+randomID())
	if err := os.MkdirAll(filepath.Dir(trashPath), 0o700); err != nil {
		return Item{}, err
	}
	movedToTrash := false
	if _, err := os.Stat(filesPath); err == nil {
		if err := os.Rename(filesPath, trashPath); err != nil {
			return Item{}, err
		}
		movedToTrash = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return Item{}, err
	}
	tx, err := a.db.BeginTx(context.Background(), nil)
	if err != nil {
		if movedToTrash {
			_ = os.Rename(trashPath, filesPath)
		}
		return Item{}, err
	}
	if _, err := tx.Exec(`DELETE FROM attachments WHERE item_id = ?`, id); err != nil {
		_ = tx.Rollback()
		if movedToTrash {
			_ = os.Rename(trashPath, filesPath)
		}
		return Item{}, err
	}
	if _, err := tx.Exec(`DELETE FROM items WHERE id = ?`, id); err != nil {
		_ = tx.Rollback()
		if movedToTrash {
			_ = os.Rename(trashPath, filesPath)
		}
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		if movedToTrash {
			_ = os.Rename(trashPath, filesPath)
		}
		return Item{}, err
	}
	if movedToTrash {
		if err := os.RemoveAll(trashPath); err != nil {
			_, _ = a.db.Exec(`INSERT OR IGNORE INTO items (id, message, created_at, created_by, visibility) VALUES (?, ?, ?, ?, ?)`, item.ID, item.Message, item.CreatedAt.Format(time.RFC3339Nano), item.CreatedBy, item.Visibility)
			for _, attachment := range item.Attachments {
				_, _ = a.db.Exec(`INSERT OR IGNORE INTO attachments (item_id, stored_name, name, size, mime_type) VALUES (?, ?, ?, ?, ?)`, item.ID, attachment.StoredName, attachment.Name, attachment.Size, attachment.MimeType)
			}
			_ = os.Rename(trashPath, filesPath)
			return Item{}, err
		}
	}
	return item, nil
}

func (a *App) listItemsForUser(user authUser) ([]Item, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	query := `SELECT id, message, created_at, created_by, visibility, source, source_name FROM items ORDER BY created_at DESC`
	var rows *sql.Rows
	var err error
	if user.IsAdmin {
		rows, err = a.db.Query(query)
	} else {
		rows, err = a.db.Query(`SELECT id, message, created_at, created_by, visibility, source, source_name FROM items WHERE visibility = ? OR created_by = ? ORDER BY created_at DESC`, visibilityShared, user.Username)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		var item Item
		var createdAt string
		if err := rows.Scan(&item.ID, &item.Message, &createdAt, &item.CreatedBy, &item.Visibility, &item.Source, &item.SourceName); err != nil {
			return nil, err
		}
		if item.Visibility == "" {
			item.Visibility = visibilityShared
		}
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		attachments, err := a.listAttachments(item.ID)
		if err != nil {
			return nil, err
		}
		item.Attachments = attachments
		items = append(items, item)
	}
	return items, rows.Err()
}

func (a *App) listAttachments(itemID string) ([]Attachment, error) {
	rows, err := a.db.Query(`SELECT stored_name, name, size, mime_type FROM attachments WHERE item_id = ? ORDER BY rowid`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attachments := []Attachment{}
	for rows.Next() {
		var attachment Attachment
		if err := rows.Scan(&attachment.StoredName, &attachment.Name, &attachment.Size, &attachment.MimeType); err != nil {
			return nil, err
		}
		attachment.URL = "/api/files/" + itemID + "/" + attachment.StoredName
		attachment.PreviewURL = previewURL(itemID, attachment.StoredName, attachment.MimeType)
		attachment.InlineURL = inlineURL(itemID, attachment.StoredName, attachment.MimeType)
		attachments = append(attachments, attachment)
	}
	return attachments, rows.Err()
}

func (a *App) lookupAttachment(trimmed string, user authUser) (Attachment, string, bool) {
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Attachment{}, "", false
	}
	itemID, storedName := parts[0], parts[1]
	a.mu.RLock()
	defer a.mu.RUnlock()
	item, err := a.getItemByIDLocked(itemID)
	if err != nil || !canAccessItem(user, item) {
		return Attachment{}, "", false
	}
	attachments, err := a.listAttachments(itemID)
	if err != nil {
		return Attachment{}, "", false
	}
	for _, attachment := range attachments {
		if attachment.StoredName == storedName {
			return attachment, filepath.Join(a.cfg.DataDir, "files", itemID, storedName), true
		}
	}
	return Attachment{}, "", false
}

func (a *App) listUsers() ([]UserRecord, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	rows, err := a.db.Query(`SELECT username, is_admin, created_at, updated_at FROM users ORDER BY username ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []UserRecord{}
	for rows.Next() {
		var user UserRecord
		var createdAt, updatedAt string
		var isAdmin int
		if err := rows.Scan(&user.Username, &isAdmin, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		user.IsAdmin = isAdmin == 1
		user.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		user.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
		users = append(users, user)
	}
	return users, rows.Err()
}

func (a *App) upsertUser(username, password string, isAdmin bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	trimmedUsername := strings.TrimSpace(username)
	trimmedPassword := strings.TrimSpace(password)
	if trimmedUsername == "" || trimmedPassword == "" {
		return errBadUserRequest
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	hash, err := hashPassword(trimmedPassword)
	if err != nil {
		return err
	}
	adminValue := 0
	if isAdmin {
		adminValue = 1
	}
	_, err = a.db.Exec(`INSERT INTO users (username, password_hash, is_admin, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(username) DO UPDATE SET password_hash = excluded.password_hash, is_admin = excluded.is_admin, updated_at = excluded.updated_at`, trimmedUsername, hash, adminValue, now, now)
	return err
}

func (a *App) changeOwnPassword(username, newPassword string) error {
	trimmedUsername := strings.TrimSpace(username)
	trimmedPassword := strings.TrimSpace(newPassword)
	if trimmedUsername == "" || trimmedPassword == "" {
		return errBadUserRequest
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	hash, err := hashPassword(trimmedPassword)
	if err != nil {
		return err
	}
	result, err := a.db.Exec(`UPDATE users SET password_hash = ?, updated_at = ? WHERE username = ?`, hash, time.Now().UTC().Format(time.RFC3339Nano), trimmedUsername)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return os.ErrNotExist
	}
	_, err = a.db.Exec(`DELETE FROM sessions WHERE username = ?`, trimmedUsername)
	return err
}

func (a *App) deleteUser(username string) error {
	trimmedUsername := strings.TrimSpace(username)
	if trimmedUsername == "" {
		return errBadUserRequest
	}
	if trimmedUsername == strings.TrimSpace(a.cfg.BootstrapAdminUsername) {
		return fmt.Errorf("%w: bootstrap admin cannot be deleted", errBadUserRequest)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	result, err := a.db.Exec(`DELETE FROM users WHERE username = ?`, trimmedUsername)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return os.ErrNotExist
	}
	// Foreign-key cascades are not enabled, so remove the user's API tokens explicitly;
	// otherwise a later account with the same name would inherit them.
	if _, err := a.db.Exec(`DELETE FROM api_tokens WHERE username = ?`, trimmedUsername); err != nil {
		return err
	}
	if _, err := a.db.Exec(`DELETE FROM drive_links WHERE owner = ?`, trimmedUsername); err != nil {
		return err
	}
	if _, err := a.db.Exec(`DELETE FROM drive_backups WHERE owner = ?`, trimmedUsername); err != nil {
		return err
	}
	_, err = a.db.Exec(`DELETE FROM sessions WHERE username = ?`, trimmedUsername)
	return err
}

func (a *App) checkPassword(username, password string) (bool, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var hash string
	if err := a.db.QueryRow(`SELECT password_hash FROM users WHERE username = ?`, strings.TrimSpace(username)).Scan(&hash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if strings.HasPrefix(hash, "$2") {
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil, nil
	}
	expected := legacyHashPassword(username, password, a.cfg.SessionSecret)
	if hmac.Equal([]byte(hash), []byte(expected)) {
		_ = a.upgradePasswordHash(username, password)
		return true, nil
	}
	return false, nil
}

func (a *App) initDatabase() error {
	stmts := []string{
		`PRAGMA journal_mode=WAL;`,
		`CREATE TABLE IF NOT EXISTS users (
			username TEXT PRIMARY KEY,
			password_hash TEXT NOT NULL,
			is_admin INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS items (
			id TEXT PRIMARY KEY,
			message TEXT NOT NULL,
			created_at TEXT NOT NULL,
			created_by TEXT NOT NULL,
			visibility TEXT NOT NULL DEFAULT 'shared',
			source TEXT NOT NULL DEFAULT 'web',
			source_name TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS attachments (
			item_id TEXT NOT NULL,
			stored_name TEXT NOT NULL,
			name TEXT NOT NULL,
			size INTEGER NOT NULL,
			mime_type TEXT NOT NULL,
			PRIMARY KEY (item_id, stored_name),
			FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE
		);`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token_hash TEXT PRIMARY KEY,
			username TEXT NOT NULL,
			user_version TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			FOREIGN KEY(username) REFERENCES users(username) ON DELETE CASCADE
		);`,
		`CREATE TABLE IF NOT EXISTS api_tokens (
			id TEXT PRIMARY KEY,
			username TEXT NOT NULL,
			name TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at TEXT NOT NULL,
			last_used_at TEXT,
			FOREIGN KEY(username) REFERENCES users(username) ON DELETE CASCADE
		);`,
		`CREATE TABLE IF NOT EXISTS uploads (
			id TEXT PRIMARY KEY,
			username TEXT NOT NULL,
			name TEXT NOT NULL,
			size INTEGER NOT NULL,
			mime_type TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		// parent_id '' is the owner's root folder.
		`CREATE TABLE IF NOT EXISTS drive_nodes (
			id TEXT PRIMARY KEY,
			owner TEXT NOT NULL,
			parent_id TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL,
			name TEXT NOT NULL,
			size INTEGER NOT NULL DEFAULT 0,
			mime_type TEXT NOT NULL DEFAULT '',
			stored_name TEXT NOT NULL DEFAULT '',
			visibility TEXT NOT NULL DEFAULT 'private',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			trashed_at TEXT NOT NULL DEFAULT ''
		);`,
		// Names are unique per folder among live nodes only, so trashed items do not block new ones.
		`CREATE UNIQUE INDEX IF NOT EXISTS drive_nodes_name ON drive_nodes(owner, parent_id, name) WHERE trashed_at = '';`,
		`CREATE INDEX IF NOT EXISTS drive_nodes_parent ON drive_nodes(parent_id);`,
		`CREATE INDEX IF NOT EXISTS drive_nodes_trash ON drive_nodes(owner, trashed_at);`,
		`CREATE INDEX IF NOT EXISTS drive_nodes_visibility ON drive_nodes(visibility);`,
		// Public links to drive files and folders (drive_links.go). expires_at '' never expires,
		// max_downloads 0 is unlimited; code is the optional 提取码.
		`CREATE TABLE IF NOT EXISTS drive_links (
			id TEXT PRIMARY KEY,
			token TEXT NOT NULL UNIQUE,
			owner TEXT NOT NULL,
			node_id TEXT NOT NULL,
			code TEXT NOT NULL DEFAULT '',
			expires_at TEXT NOT NULL DEFAULT '',
			max_downloads INTEGER NOT NULL DEFAULT 0,
			downloads INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		);`,
		// Every file a photo backup has ever stored (drive_backup.go). Rows stay when the file is
		// deleted from the drive, so a backup does not bring back what the user threw away.
		`CREATE TABLE IF NOT EXISTS drive_backups (
			owner TEXT NOT NULL,
			hash TEXT NOT NULL,
			alias TEXT NOT NULL DEFAULT '',
			taken_on TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			PRIMARY KEY (owner, hash)
		);`,
		`CREATE INDEX IF NOT EXISTS drive_backups_alias ON drive_backups(owner, alias);`,
		`CREATE INDEX IF NOT EXISTS drive_links_owner ON drive_links(owner);`,
		`CREATE INDEX IF NOT EXISTS drive_links_node ON drive_links(node_id);`,
	}
	for _, stmt := range stmts {
		if _, err := a.db.Exec(stmt); err != nil {
			return err
		}
	}
	if _, err := a.db.Exec(`ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return err
	}
	if _, err := a.db.Exec(`ALTER TABLE users ADD COLUMN updated_at TEXT`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return err
	}
	if _, err := a.db.Exec(`ALTER TABLE items ADD COLUMN visibility TEXT NOT NULL DEFAULT 'shared'`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return err
	}
	// source: "web" (browser session) or "api" (API token); source_name keeps the token's name at upload time.
	if _, err := a.db.Exec(`ALTER TABLE items ADD COLUMN source TEXT NOT NULL DEFAULT 'web'`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return err
	}
	if _, err := a.db.Exec(`ALTER TABLE items ADD COLUMN source_name TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return err
	}
	if _, err := a.db.Exec(`ALTER TABLE drive_nodes ADD COLUMN content_hash TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return err
	}
	if _, err := a.db.Exec(`CREATE INDEX IF NOT EXISTS drive_nodes_hash ON drive_nodes(owner, content_hash)`); err != nil {
		return err
	}
	if _, err := a.db.Exec(`UPDATE users SET updated_at = COALESCE(NULLIF(updated_at, ''), created_at, ?)`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err := a.db.Exec(`UPDATE items SET visibility = COALESCE(NULLIF(visibility, ''), 'shared')`); err != nil {
		return err
	}
	if _, err := a.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := a.bootstrapAdmin(); err != nil {
		return err
	}
	if err := a.migrateLegacyItemsJSON(); err != nil {
		return err
	}
	if err := a.fixGenericMimeTypes(); err != nil {
		return err
	}
	return a.convertStoredHEIC()
}

func (a *App) bootstrapAdmin() error {
	username := strings.TrimSpace(a.cfg.BootstrapAdminUsername)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	var existingHash string
	var isAdmin int
	err := a.db.QueryRow(`SELECT password_hash, is_admin FROM users WHERE username = ?`, username).Scan(&existingHash, &isAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		hash, hashErr := hashPassword(a.cfg.BootstrapAdminPassword)
		if hashErr != nil {
			return hashErr
		}
		_, err = a.db.Exec(`INSERT INTO users (username, password_hash, is_admin, created_at, updated_at) VALUES (?, ?, 1, ?, ?)`, username, hash, now, now)
		return err
	}
	if err != nil {
		return err
	}

	passwordMatches := false
	if strings.HasPrefix(existingHash, "$2") {
		passwordMatches = bcrypt.CompareHashAndPassword([]byte(existingHash), []byte(a.cfg.BootstrapAdminPassword)) == nil
	} else {
		passwordMatches = hmac.Equal([]byte(existingHash), []byte(legacyHashPassword(username, a.cfg.BootstrapAdminPassword, a.cfg.SessionSecret)))
	}
	if passwordMatches && isAdmin == 1 {
		return nil
	}

	hash, err := hashPassword(a.cfg.BootstrapAdminPassword)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(`UPDATE users SET password_hash = ?, is_admin = 1, updated_at = ? WHERE username = ?`, hash, now, username)
	return err
}

func (a *App) createSession(username, version string) (string, time.Time, error) {
	expiresAt := time.Now().UTC().Add(sessionLifetime)
	token := randomID() + randomID()
	tokenHash := sha256Hex(token)
	_, err := a.db.Exec(
		`INSERT INTO sessions (token_hash, username, user_version, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash,
		username,
		version,
		expiresAt.Format(time.RFC3339Nano),
		time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

func (a *App) deleteSession(token string) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	_, err := a.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, sha256Hex(token))
	return err
}

func (a *App) lookupSession(token string) (authSession, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var session authSession
	var expiresAt string
	err := a.db.QueryRow(`SELECT username, user_version, expires_at FROM sessions WHERE token_hash = ?`, sha256Hex(token)).Scan(&session.Username, &session.Version, &expiresAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return authSession{}, os.ErrNotExist
		}
		return authSession{}, err
	}
	parsed, err := time.Parse(time.RFC3339Nano, expiresAt)
	if err != nil {
		return authSession{}, err
	}
	session.ExpiresAt = parsed
	return session, nil
}

func (a *App) migrateLegacyItemsJSON() error {
	legacyPath := filepath.Join(a.cfg.DataDir, "items.json")
	data, err := os.ReadFile(legacyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var items []Item
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.CreatedBy == "" {
			item.CreatedBy = a.cfg.BootstrapAdminUsername
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO items (id, message, created_at, created_by) VALUES (?, ?, ?, ?)`, item.ID, item.Message, item.CreatedAt.Format(time.RFC3339Nano), item.CreatedBy); err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, attachment := range item.Attachments {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO attachments (item_id, stored_name, name, size, mime_type) VALUES (?, ?, ?, ?, ?)`, item.ID, attachment.StoredName, attachment.Name, attachment.Size, attachment.MimeType); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return os.Rename(legacyPath, legacyPath+".migrated")
}

func (a *App) getItemByIDLocked(id string) (Item, error) {
	var item Item
	var createdAt string
	if err := a.db.QueryRow(`SELECT id, message, created_at, created_by, visibility, source, source_name FROM items WHERE id = ?`, id).Scan(&item.ID, &item.Message, &createdAt, &item.CreatedBy, &item.Visibility, &item.Source, &item.SourceName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, os.ErrNotExist
		}
		return Item{}, err
	}
	if item.Visibility == "" {
		item.Visibility = visibilityShared
	}
	item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	attachments, err := a.listAttachments(id)
	if err != nil {
		return Item{}, err
	}
	item.Attachments = attachments
	return item, nil
}

func normalizeVisibility(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", visibilityShared:
		return visibilityShared, nil
	case visibilityPrivate:
		return visibilityPrivate, nil
	default:
		return "", newBadItemRequest("visibility must be shared or private")
	}
}

func canAccessItem(user authUser, item Item) bool {
	if user.IsAdmin {
		return true
	}
	return item.Visibility == visibilityShared || item.CreatedBy == user.Username
}

// sessionOnly rejects requests authenticated with an API token, so a leaked token
// cannot create, delete or re-password users, even when it belongs to an admin.
func sessionOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, hasBearer := bearerToken(r); hasBearer {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "API tokens cannot manage accounts; sign in with a browser"})
			return
		}
		next(w, r)
	}
}

func (a *App) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.authenticatedUser(r); !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		next(w, r)
	}
}

func (a *App) authenticatedUser(r *http.Request) (authUser, bool) {
	if token, present := bearerToken(r); present {
		return a.userFromAPIToken(token)
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil || cookie.Value == "" {
		return authUser{}, false
	}
	session, err := a.lookupSession(cookie.Value)
	if err != nil {
		return authUser{}, false
	}
	if time.Now().UTC().After(session.ExpiresAt) {
		_ = a.deleteSession(cookie.Value)
		return authUser{}, false
	}
	user, err := a.lookupAuthUser(session.Username)
	if err != nil {
		return authUser{}, false
	}
	if user.Version != session.Version {
		_ = a.deleteSession(cookie.Value)
		return authUser{}, false
	}
	return user, true
}

func (a *App) lookupAuthUser(username string) (authUser, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var user authUser
	var isAdmin int
	if err := a.db.QueryRow(`SELECT username, is_admin, updated_at FROM users WHERE username = ?`, username).Scan(&user.Username, &isAdmin, &user.Version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return authUser{}, os.ErrNotExist
		}
		return authUser{}, err
	}
	user.IsAdmin = isAdmin == 1
	return user, nil
}

func hashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func legacyHashPassword(username, password, sessionSecret string) string {
	mac := hmac.New(sha256.New, []byte(sessionSecret))
	_, _ = mac.Write([]byte(username))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (a *App) upgradePasswordHash(username, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(`UPDATE users SET password_hash = ?, updated_at = ? WHERE username = ?`, hash, time.Now().UTC().Format(time.RFC3339Nano), strings.TrimSpace(username))
	return err
}

// describeForm summarizes a rejected upload for the log: field names, sizes and types, never contents.
// Field names typed into iOS Shortcuts easily pick up stray spaces or capitals
// ("attachments "), so form fields are matched ignoring surrounding space and case.
func looseKeyMatches(key, want string) bool {
	return strings.EqualFold(strings.TrimSpace(key), want)
}

func formValueLoose(form url.Values, want string) string {
	if v := form.Get(want); v != "" {
		return v
	}
	keys := make([]string, 0, len(form))
	for key := range form {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if looseKeyMatches(key, want) && len(form[key]) > 0 && form[key][0] != "" {
			return form[key][0]
		}
	}
	return ""
}

func formFilesLoose(fileForm map[string][]*multipart.FileHeader, want string) []*multipart.FileHeader {
	keys := make([]string, 0, len(fileForm))
	for key := range fileForm {
		if looseKeyMatches(key, want) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var files []*multipart.FileHeader
	for _, key := range keys {
		files = append(files, fileForm[key]...)
	}
	return files
}

func describeForm(r *http.Request) string {
	parts := []string{"content-type=" + r.Header.Get("Content-Type")}
	if r.MultipartForm != nil {
		for key, values := range r.MultipartForm.Value {
			for _, v := range values {
				parts = append(parts, fmt.Sprintf("value %q (%d bytes)", key, len(v)))
			}
		}
		for key, files := range r.MultipartForm.File {
			for _, f := range files {
				parts = append(parts, fmt.Sprintf("file %q name=%q type=%q size=%d", key, f.Filename, f.Header.Get("Content-Type"), f.Size))
			}
		}
	} else {
		for key, values := range r.PostForm {
			parts = append(parts, fmt.Sprintf("value %q x%d", key, len(values)))
		}
	}
	return strings.Join(parts, ", ")
}

func randomID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func methodNotAllowed(w http.ResponseWriter, methods ...string) {
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

func previewURL(itemID, storedName, mimeType string) string {
	if isSafePreviewMimeType(mimeType) {
		return "/api/previews/" + itemID + "/" + storedName
	}
	return ""
}

func inlineURL(itemID, storedName, mimeType string) string {
	if _, ok := inlineContentType(mimeType); ok {
		return "/api/files/" + itemID + "/" + storedName + "?inline=1"
	}
	return ""
}

// inlineContentType reports the Content-Type to use when the browser may display an
// attachment itself. Only passive formats are allowed: HTML, SVG, XML and anything
// scriptable are always forced to download.
func inlineContentType(mimeType string) (string, bool) {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch base {
	case "image/png", "image/jpeg", "image/gif", "image/webp",
		"application/pdf",
		"audio/mpeg", "audio/mp4", "audio/x-m4a", "audio/aac", "audio/wav", "audio/x-wav", "audio/ogg",
		"video/mp4", "video/quicktime", "video/webm":
		return base, true
	case "text/plain", "text/markdown", "text/csv", "application/json":
		return "text/plain; charset=utf-8", true
	default:
		return "", false
	}
}

// contentDisposition builds an RFC 6266 header value with an ASCII fallback filename
// and an RFC 5987 UTF-8 filename*, so non-ASCII names survive on iOS Safari and others.
func contentDisposition(disposition, name string) string {
	var fallback, encoded strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r > 0x7e || r == '"' || r == '\\' {
			fallback.WriteByte('_')
		} else {
			fallback.WriteRune(r)
		}
	}
	for _, b := range []byte(name) {
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || strings.IndexByte("!#$&+-.^_`|~", b) >= 0 {
			encoded.WriteByte(b)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", b)
		}
	}
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, disposition, fallback.String(), encoded.String())
}

func isSafePreviewMimeType(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0])) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func cleanupFiles(paths []string) {
	for _, path := range paths {
		_ = os.RemoveAll(path)
	}
}

func (a *App) enforceOrigin(r *http.Request) error {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return nil
	}
	// Bearer-token requests carry no ambient credentials, so they are not exposed to CSRF.
	// (Browsers cannot attach an Authorization header cross-origin without a CORS preflight we never allow.)
	if _, present := bearerToken(r); present {
		return nil
	}
	if len(a.cfg.AllowedOrigins) == 0 {
		return nil
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return errors.New("missing origin")
	}
	for _, allowed := range a.cfg.AllowedOrigins {
		if origin == allowed {
			return nil
		}
	}
	return errors.New("origin not allowed")
}
