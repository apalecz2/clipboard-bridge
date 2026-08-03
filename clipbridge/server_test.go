package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const testOrigin = "https://clip.example.com"

func newTestServer(t *testing.T, cfg *Config) (*httptest.Server, *Hub) {
	t.Helper()
	static, err := fs.Sub(webFS, "web")
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(cfg)
	srv := NewServer(cfg, hub, NewAuth(cfg), static)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, hub
}

func do(t *testing.T, ts *httptest.Server, req *http.Request) *http.Response {
	t.Helper()
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func apiRequest(t *testing.T, cfg *Config, method, url string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", cfg.APIToken)
	return req
}

func multipartBody(t *testing.T, field, filename, contentType string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := make(map[string][]string)
	h["Content-Disposition"] = []string{`form-data; name="` + field + `"; filename="` + filename + `"`}
	if contentType != "" {
		h["Content-Type"] = []string{contentType}
	}
	part, err := w.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}

func TestHealthIsPublicAndLeaksNothing(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)
	hub.SetText("a secret")

	res := do(t, ts, mustRequest(t, "GET", ts.URL+"/health", nil))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if strings.Contains(string(body), "secret") {
		t.Fatalf("health leaked state: %s", body)
	}
}

func TestProtectedRoutesRequireCredentials(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	for _, path := range []string{"/api/text", "/api/state", "/api/file/abc"} {
		res := do(t, ts, mustRequest(t, "GET", ts.URL+path, nil))
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s status = %d, want 401", path, res.StatusCode)
		}
	}
}

func TestAPIKeyUnlocksTextRoundTrip(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	post := apiRequest(t, cfg, "POST", ts.URL+"/api/text", strings.NewReader("from a script"))
	if res := do(t, ts, post); res.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", res.StatusCode)
	}

	res := do(t, ts, apiRequest(t, cfg, "GET", ts.URL+"/api/text", nil))
	body, _ := io.ReadAll(res.Body)
	if string(body) != "from a script" {
		t.Fatalf("GET /api/text = %q", body)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content type = %q", ct)
	}
}

func TestUploadDownloadRoundTrip(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	payload := []byte("screenshot bytes")
	body, ctype := multipartBody(t, "file", "shot.png", "image/png", payload)
	req := apiRequest(t, cfg, "POST", ts.URL+"/api/upload", body)
	req.Header.Set("Content-Type", ctype)

	res := do(t, ts, req)
	if res.StatusCode != http.StatusCreated {
		got, _ := io.ReadAll(res.Body)
		t.Fatalf("upload status = %d (%s), want 201", res.StatusCode, got)
	}

	var meta Blob
	if err := json.NewDecoder(res.Body).Decode(&meta); err != nil {
		t.Fatal(err)
	}
	if meta.Name != "shot.png" || meta.Size != int64(len(payload)) || meta.MIME != "image/png" {
		t.Fatalf("metadata = %+v", meta)
	}
	if len(meta.ID) != 16 {
		t.Fatalf("id = %q, want 16 hex chars", meta.ID)
	}

	dl := do(t, ts, apiRequest(t, cfg, "GET", ts.URL+"/api/file/"+meta.ID, nil))
	if dl.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d", dl.StatusCode)
	}
	got, _ := io.ReadAll(dl.Body)
	if !bytes.Equal(got, payload) {
		t.Fatalf("download = %q, want %q", got, payload)
	}
	if dl.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatal("range requests not advertised; mobile Safari will not play video")
	}
}

func TestDownloadServesRanges(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)

	meta, _, err := hub.AddBlob("clip.mp4", "video/mp4", []byte("0123456789"))
	if err != nil {
		t.Fatal(err)
	}

	req := apiRequest(t, cfg, "GET", ts.URL+"/api/file/"+meta.ID, nil)
	req.Header.Set("Range", "bytes=2-5")
	res := do(t, ts, req)

	if res.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != "2345" {
		t.Fatalf("range body = %q, want %q", body, "2345")
	}
}

func TestExpiredFileIs410AndUnknownIs404(t *testing.T) {
	cfg := testConfig()
	cfg.FileTTL = time.Millisecond
	ts, hub := newTestServer(t, cfg)

	meta, _, err := hub.AddBlob("gone.txt", "text/plain", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	hub.Sweep(time.Now().Add(time.Second))

	res := do(t, ts, apiRequest(t, cfg, "GET", ts.URL+"/api/file/"+meta.ID, nil))
	if res.StatusCode != http.StatusGone {
		t.Fatalf("expired status = %d, want 410", res.StatusCode)
	}

	res = do(t, ts, apiRequest(t, cfg, "GET", ts.URL+"/api/file/0123456789abcdef", nil))
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown status = %d, want 404", res.StatusCode)
	}
}

func TestUploadOverPerFileCapIs413(t *testing.T) {
	cfg := testConfig()
	cfg.MaxFileBytes = 1024
	cfg.MaxTotalBytes = 1 << 20
	ts, hub := newTestServer(t, cfg)

	body, ctype := multipartBody(t, "file", "big.bin", "application/octet-stream", make([]byte, 4096))
	req := apiRequest(t, cfg, "POST", ts.URL+"/api/upload", body)
	req.Header.Set("Content-Type", ctype)

	res := do(t, ts, req)
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", res.StatusCode)
	}
	if hub.Bytes() != 0 {
		t.Fatalf("rejected upload retained %d bytes", hub.Bytes())
	}
}

func TestUploadOverTotalCapIs507AndNamesTheOldestFile(t *testing.T) {
	cfg := testConfig()
	cfg.MaxFileBytes = 1024
	cfg.MaxTotalBytes = 1200
	ts, hub := newTestServer(t, cfg)

	if _, _, err := hub.AddBlob("first.bin", "application/octet-stream", make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}

	body, ctype := multipartBody(t, "file", "second.bin", "application/octet-stream", make([]byte, 900))
	req := apiRequest(t, cfg, "POST", ts.URL+"/api/upload", body)
	req.Header.Set("Content-Type", ctype)

	res := do(t, ts, req)
	if res.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want 507", res.StatusCode)
	}
	got, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(got), "first.bin") {
		t.Fatalf("507 body does not name the oldest file: %s", got)
	}
	if hub.Bytes() != 1000 {
		t.Fatalf("bytes = %d, want 1000", hub.Bytes())
	}
}

// Uploads must never touch a filesystem: r.ParseMultipartForm would spill to
// temp files past its memory budget, quietly defeating the whole design. With
// the temp directory pointed somewhere unusable, a spill would fail loudly.
func TestUploadNeverTouchesTheFilesystem(t *testing.T) {
	missing := t.TempDir() + "/definitely-not-here"
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, missing)
	}

	cfg := testConfig()
	cfg.MaxFileBytes = 8 << 20
	cfg.MaxTotalBytes = 16 << 20
	ts, hub := newTestServer(t, cfg)

	// Comfortably past multipart's default 32 MiB-equivalent memory budget
	// scaled down: any spill-to-disk implementation would break here.
	payload := bytes.Repeat([]byte("x"), 4<<20)
	body, ctype := multipartBody(t, "file", "large.bin", "application/octet-stream", payload)
	req := apiRequest(t, cfg, "POST", ts.URL+"/api/upload", body)
	req.Header.Set("Content-Type", ctype)

	res := do(t, ts, req)
	if res.StatusCode != http.StatusCreated {
		got, _ := io.ReadAll(res.Body)
		t.Fatalf("status = %d (%s), want 201", res.StatusCode, got)
	}
	if hub.Bytes() != int64(len(payload)) {
		t.Fatalf("bytes = %d, want %d", hub.Bytes(), len(payload))
	}
	if entries, err := os.ReadDir(missing); err == nil && len(entries) > 0 {
		t.Fatalf("upload wrote %d files to the temp directory", len(entries))
	}
}

func TestUploadRequiresAPartNamedFile(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	body, ctype := multipartBody(t, "attachment", "x.bin", "application/octet-stream", []byte("x"))
	req := apiRequest(t, cfg, "POST", ts.URL+"/api/upload", body)
	req.Header.Set("Content-Type", ctype)

	if res := do(t, ts, req); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", res.StatusCode)
	}
}

func TestStateSnapshotIsJSON(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)
	hub.SetText("first")
	hub.SetText("second")
	hub.AddBlob("a.txt", "text/plain", []byte("hi"))

	res := do(t, ts, apiRequest(t, cfg, "GET", ts.URL+"/api/state", nil))
	var snap snapshotPayload
	if err := json.NewDecoder(res.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Text != "second" || len(snap.History) != 1 || len(snap.Files) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.Files[0].Size != 2 {
		t.Fatalf("file size = %d, want 2", snap.Files[0].Size)
	}
}

func TestUploadedHTMLIsNotServedInline(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)

	meta, _, err := hub.AddBlob("evil.html", "text/html", []byte("<script>alert(1)</script>"))
	if err != nil {
		t.Fatal(err)
	}

	res := do(t, ts, apiRequest(t, cfg, "GET", ts.URL+"/api/file/"+meta.ID, nil))
	if cd := res.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("Content-Disposition = %q, want attachment for HTML", cd)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff on a file download")
	}
}

func TestIndexIsServedForTheRoot(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	res := do(t, ts, mustRequest(t, "GET", ts.URL+"/", nil))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "clipbridge") {
		t.Fatal("root did not serve the app shell")
	}
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		`../../etc/passwd`:      "passwd",
		`C:\Users\me\shot.png`:  "shot.png",
		"with\nnewline.txt":     "withnewline.txt",
		`"quoted".bin`:          "quoted.bin",
		"":                      "clipboard-file",
		"...":                   "clipboard-file",
		"ordinary name (1).jpg": "ordinary name (1).jpg",
	}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func mustRequest(t *testing.T, method, url string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	return req
}
