package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"
)

// multipartSlack is headroom over MAX_FILE_BYTES for multipart boundaries and
// part headers, so a file of exactly the maximum size is not rejected by the
// framing around it.
const multipartSlack = 8 << 10

// maxUploadParts bounds how many parts are walked looking for "file".
const maxUploadParts = 10

// Server wires the hub, auth and static assets onto one mux.
type Server struct {
	cfg    *Config
	hub    *Hub
	auth   *Auth
	static fs.FS
}

func NewServer(cfg *Config, hub *Hub, auth *Auth, static fs.FS) *Server {
	return &Server{cfg: cfg, hub: hub, auth: auth, static: static}
}

// Handler builds the routing table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Public: the health probe leaks no state, and the shell is the login page.
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /api/auth/login", s.withOriginLenient(s.auth.HandleLogin))
	mux.HandleFunc("POST /api/auth/logout", s.auth.HandleLogout)
	mux.HandleFunc("GET /api/auth/me", s.auth.HandleMe)
	mux.HandleFunc("GET /", s.handleStatic)

	// Authenticated. Everything below is wrapped by the same middleware,
	// including the WebSocket upgrade, which is an ordinary HTTP request.
	protect := func(h http.HandlerFunc) http.Handler { return s.auth.Middleware(h) }
	mux.Handle("GET /ws", protect(s.handleWS))
	mux.Handle("POST /api/upload", protect(s.withOrigin(s.handleUpload)))
	mux.Handle("GET /api/file/{id}", protect(s.handleDownload))
	mux.Handle("GET /api/text", protect(s.handleGetText))
	mux.Handle("POST /api/text", protect(s.withOrigin(s.handlePostText)))
	mux.Handle("GET /api/state", protect(s.handleState))

	return securityHeaders(mux)
}

// --- origin enforcement -----------------------------------------------------

// withOrigin requires either a valid API key or a configured Origin. Cookies
// are SameSite=Lax so a cross-site fetch cannot carry one, but the check costs
// nothing and covers the WebSocket case, where CORS does not apply at all.
//
// With login disabled there is no API key to tell a script apart, so a
// missing Origin is let through, as on the login route: browsers always send
// Origin on a POST, so this still stops another site's page from writing to
// the clipboard through a visitor's browser.
func (s *Server) withOrigin(next http.HandlerFunc) http.HandlerFunc {
	if !s.cfg.RequireLogin {
		return s.withOriginLenient(next)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if s.originOK(r) {
			next(w, r)
			return
		}
		s.rejectOrigin(w, r)
	}
}

// withOriginLenient allows a missing Origin (a script, which cannot be a
// confused-deputy browser) but rejects a present-and-unconfigured one.
func (s *Server) withOriginLenient(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" || s.cfg.OriginAllowed(origin) {
			next(w, r)
			return
		}
		s.rejectOrigin(w, r)
	}
}

// rejectOrigin logs the exact Origin the browser sent, because the fix for a
// mismatch is almost always to copy that value into ALLOWED_ORIGINS.
func (s *Server) rejectOrigin(w http.ResponseWriter, r *http.Request) {
	slog.Warn("origin not allowed",
		"origin", r.Header.Get("Origin"),
		"path", r.URL.Path,
		"allowed", s.cfg.AllowedOrigins)
	writeJSONError(w, http.StatusForbidden, "origin not allowed")
}

func (s *Server) originOK(r *http.Request) bool {
	if key := r.Header.Get("X-API-Key"); key != "" && s.auth.Authenticated(r) {
		return true
	}
	return s.cfg.OriginAllowed(r.Header.Get("Origin"))
}

// --- handlers ---------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	// WebSockets are not subject to CORS: without this check any page in any
	// tab could open a socket here and the session cookie would ride along.
	if !s.originOK(r) {
		s.rejectOrigin(w, r)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns:  s.cfg.OriginHosts(),
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		slog.Warn("websocket accept failed", "err", err)
		return
	}

	client := NewClient(r.Context(), s.hub, conn)
	snapshot := s.hub.AddClient(client)
	client.SendFrame(snapshot)
	slog.Debug("client connected", "clients", s.hub.ClientCount())

	// Headroom over MAX_TEXT_BYTES because JSON escaping inflates the frame:
	// a legal paste full of quotes or newlines would otherwise trip the read
	// limit and drop the connection instead of getting a clean error back.
	client.Run(4*s.cfg.MaxTextBytes + 4096)
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	remaining := s.hub.Remaining()
	if remaining <= 0 {
		s.writeStorageFull(w)
		return
	}

	// Hard stop on the wire, before any of it is retained.
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxFileBytes+multipartSlack)

	// Deliberately NOT ParseMultipartForm: it spills to temp files on /tmp
	// past its memory budget, which would quietly defeat the whole design.
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}

	limit := remaining
	if s.cfg.MaxFileBytes < limit {
		limit = s.cfg.MaxFileBytes
	}

	for i := 0; i < maxUploadParts; i++ {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.writeUploadError(w, err)
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}

		var buf bytes.Buffer
		n, err := io.Copy(&buf, io.LimitReader(part, limit+1))
		_ = part.Close()
		if err != nil {
			s.writeUploadError(w, err)
			return
		}
		if n > limit {
			// Which ceiling did it hit?
			if limit < s.cfg.MaxFileBytes {
				s.writeStorageFull(w)
			} else {
				writeJSONError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("file exceeds the %s per-upload limit", humanBytes(s.cfg.MaxFileBytes)))
			}
			return
		}
		if n == 0 {
			writeJSONError(w, http.StatusBadRequest, "empty file")
			return
		}

		name := sanitizeFilename(part.FileName())
		mimeType := resolveMIME(part.Header.Get("Content-Type"), name, buf.Bytes())

		meta, seq, err := s.hub.AddBlob(name, mimeType, buf.Bytes())
		if err != nil {
			if errors.Is(err, ErrStorageFull) {
				s.writeStorageFull(w)
				return
			}
			slog.Error("store blob", "err", err)
			writeJSONError(w, http.StatusInternalServerError, "could not store file")
			return
		}

		s.hub.Broadcast(newFrame(TypeFile, "", seq, meta))
		slog.Info("stored file", "id", meta.ID, "name", meta.Name, "size", meta.Size, "total", s.hub.Bytes())
		writeJSON(w, http.StatusCreated, meta)
		return
	}

	writeJSONError(w, http.StatusBadRequest, "no part named \"file\"")
}

func (s *Server) writeUploadError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeJSONError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("file exceeds the %s per-upload limit", humanBytes(s.cfg.MaxFileBytes)))
		return
	}
	writeJSONError(w, http.StatusBadRequest, "could not read upload")
}

// writeStorageFull answers 507 and names the file that will free space first,
// so the caller knows how long to wait rather than just that it failed.
func (s *Server) writeStorageFull(w http.ResponseWriter) {
	msg := fmt.Sprintf("buffer full (%s of %s used)",
		humanBytes(s.hub.Bytes()), humanBytes(s.cfg.MaxTotalBytes))
	if oldest, ok := s.hub.OldestFile(); ok {
		wait := time.Until(oldest.ExpiresAt).Round(time.Second)
		if wait < 0 {
			wait = 0
		}
		msg = fmt.Sprintf("%s; %q (%s) frees up in %s",
			msg, oldest.Name, humanBytes(oldest.Size), wait)
	}
	writeJSONError(w, http.StatusInsufficientStorage, msg)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	blob, status := s.hub.Blob(id)
	switch status {
	case blobExpired:
		// 410 rather than 404 so a script can tell "it aged out" from "that
		// ID never existed".
		writeJSONError(w, http.StatusGone, "file expired")
		return
	case blobUnknown:
		writeJSONError(w, http.StatusNotFound, "no such file")
		return
	}

	w.Header().Set("Content-Type", blob.MIME)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Uploads are arbitrary bytes served from the app's own origin; sandbox
	// them so an HTML or SVG payload cannot reach back into the session.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", contentDisposition(blob.Name, blob.MIME))

	// ServeContent gets range requests and conditional headers for free, which
	// mobile Safari requires before it will play a video at all.
	http.ServeContent(w, r, blob.Name, blob.CreatedAt, bytes.NewReader(blob.Data))
}

func (s *Server) handleGetText(w http.ResponseWriter, r *http.Request) {
	entry := s.hub.Text()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Clipbridge-Seq", fmt.Sprint(entry.Seq))
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = io.WriteString(w, entry.Content)
}

func (s *Server) handlePostText(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxTextBytes+1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("text exceeds the %s limit", humanBytes(s.cfg.MaxTextBytes)))
			return
		}
		writeJSONError(w, http.StatusBadRequest, "could not read body")
		return
	}

	seq, _, err := s.hub.SetText(string(body))
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("text exceeds the %s limit", humanBytes(s.cfg.MaxTextBytes)))
		return
	}

	// No clientId: this did not come from a browser, so every client should
	// apply it.
	s.hub.Broadcast(newFrame(TypeText, "", seq, textPayload{Content: string(body)}))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "seq": seq})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.hub.Snapshot())
}

// --- static -----------------------------------------------------------------

var staticTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".svg":  "image/svg+xml",
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}

	ext := filepath.Ext(name)
	ctype, ok := staticTypes[ext]
	if !ok {
		http.NotFound(w, r)
		return
	}

	data, err := fs.ReadFile(s.static, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, buildTime, bytes.NewReader(data))
}

// buildTime gives the embedded assets a stable modification time so
// conditional requests work across a reload but not across a redeploy.
var buildTime = time.Now()

// --- helpers ----------------------------------------------------------------

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if !strings.HasPrefix(r.URL.Path, "/api/file/") {
			h.Set("Content-Security-Policy",
				"default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; "+
					"style-src 'self'; script-src 'self'; connect-src 'self' ws: wss:; "+
					"base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("write json", "err", err)
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// sanitizeFilename reduces an uploaded name to something safe to echo back and
// to put in a Content-Disposition header. Display only; nothing is opened by
// this name because nothing touches a filesystem.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' {
			return -1
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	name = strings.Trim(name, ".")
	if name == "" {
		name = "clipboard-file"
	}
	if len(name) > 120 {
		ext := filepath.Ext(name)
		if len(ext) > 16 {
			ext = ""
		}
		name = name[:120-len(ext)] + ext
	}
	return name
}

// inlineTypes are the MIME types shown in the browser rather than downloaded.
// Anything scriptable in the app's own origin stays an attachment.
func inlineOK(mimeType string) bool {
	switch {
	case mimeType == "image/svg+xml":
		return false
	case strings.HasPrefix(mimeType, "image/"),
		strings.HasPrefix(mimeType, "video/"),
		strings.HasPrefix(mimeType, "audio/"):
		return true
	case mimeType == "text/plain; charset=utf-8", mimeType == "text/plain":
		return true
	case mimeType == "application/pdf":
		return true
	}
	return false
}

func contentDisposition(name, mimeType string) string {
	kind := "attachment"
	if inlineOK(mimeType) {
		kind = "inline"
	}
	ascii := strings.Map(func(r rune) rune {
		if r > 126 || r < 32 || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	return fmt.Sprintf("%s; filename=%q; filename*=UTF-8''%s", kind, ascii, url.PathEscape(name))
}

// resolveMIME trusts the client's declared type only if it parses, falling
// back to the extension and then to sniffing the bytes.
func resolveMIME(declared, name string, data []byte) string {
	if declared != "" {
		if mt, _, err := mime.ParseMediaType(declared); err == nil && mt != "application/octet-stream" {
			return mt
		}
	}
	if ext := filepath.Ext(name); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			if mt, _, err := mime.ParseMediaType(byExt); err == nil {
				return mt
			}
		}
	}
	sniff := data
	if len(sniff) > 512 {
		sniff = sniff[:512]
	}
	mt, _, err := mime.ParseMediaType(http.DetectContentType(sniff))
	if err != nil {
		return "application/octet-stream"
	}
	return mt
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
