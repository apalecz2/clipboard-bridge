package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dialWS(t *testing.T, ts *httptest.Server, cfg *Config, header http.Header) *websocket.Conn {
	t.Helper()
	if header == nil {
		header = http.Header{}
		header.Set("X-API-Key", cfg.APIToken)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient: ts.Client(),
		HTTPHeader: header,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func readFrame(t *testing.T, conn *websocket.Conn) *Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var f Frame
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	return &f
}

// readFrameNoFatal reads one frame, returning nil once the connection ends.
// Unlike readFrame it is safe to call from a goroutine other than the test's.
func readFrameNoFatal(conn *websocket.Conn) *Frame {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, data, err := conn.Read(ctx)
	if err != nil {
		return nil
	}
	var f Frame
	if err := json.Unmarshal(data, &f); err != nil {
		return nil
	}
	return &f
}

// awaitFrame reads until a frame of the wanted type arrives, so an unrelated
// frame queued ahead of it does not fail the test.
func awaitFrame(t *testing.T, conn *websocket.Conn, typ string) *Frame {
	t.Helper()
	for i := 0; i < 8; i++ {
		f := readFrame(t, conn)
		if f.Type == typ {
			return f
		}
	}
	t.Fatalf("no %q frame arrived", typ)
	return nil
}

func sendFrame(t *testing.T, conn *websocket.Conn, f *Frame) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestSnapshotArrivesImmediatelyOnConnect(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)
	hub.SetText("already here")
	hub.AddBlob("a.txt", "text/plain", []byte("hi"))

	conn := dialWS(t, ts, cfg, nil)
	f := awaitFrame(t, conn, TypeSnapshot)

	var snap snapshotPayload
	if err := json.Unmarshal(f.Payload, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Text != "already here" {
		t.Fatalf("snapshot text = %q", snap.Text)
	}
	if len(snap.Files) != 1 || snap.Files[0].Name != "a.txt" {
		t.Fatalf("snapshot files = %+v", snap.Files)
	}
	if f.ClientID != "" {
		t.Fatalf("snapshot carried a clientId (%q); it is server-originated", f.ClientID)
	}
}

func TestTextIsBroadcastToEveryClientWithTheSendersID(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	a := dialWS(t, ts, cfg, nil)
	b := dialWS(t, ts, cfg, nil)
	awaitFrame(t, a, TypeSnapshot)
	awaitFrame(t, b, TypeSnapshot)

	sendFrame(t, a, newFrame(TypeText, "client-a", 0, textPayload{Content: "pasted on the laptop"}))

	// The other device sees it.
	got := awaitFrame(t, b, TypeText)
	var payload textPayload
	if err := json.Unmarshal(got.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Content != "pasted on the laptop" {
		t.Fatalf("content = %q", payload.Content)
	}
	// Carrying the sender's ID is what lets the sender drop its own echo
	// instead of having its textarea overwritten mid-keystroke.
	if got.ClientID != "client-a" {
		t.Fatalf("clientId = %q, want client-a", got.ClientID)
	}
	if got.Seq == 0 {
		t.Fatal("broadcast carried no sequence number")
	}

	// The sender is told it synced.
	ack := awaitFrame(t, a, TypeAck)
	if ack.Seq != got.Seq {
		t.Fatalf("ack seq = %d, broadcast seq = %d", ack.Seq, got.Seq)
	}
}

func TestUploadIsBroadcastAsAServerOriginatedFileFrame(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	conn := dialWS(t, ts, cfg, nil)
	awaitFrame(t, conn, TypeSnapshot)

	body, ctype := multipartBody(t, "file", "shot.png", "image/png", []byte("bytes"))
	req := apiRequest(t, cfg, "POST", ts.URL+"/api/upload", body)
	req.Header.Set("Content-Type", ctype)
	if res := do(t, ts, req); res.StatusCode != http.StatusCreated {
		got, _ := io.ReadAll(res.Body)
		t.Fatalf("upload status = %d (%s)", res.StatusCode, got)
	}

	f := awaitFrame(t, conn, TypeFile)
	var meta Blob
	if err := json.Unmarshal(f.Payload, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Name != "shot.png" || meta.ExpiresAt.IsZero() {
		t.Fatalf("file payload = %+v", meta)
	}
	if f.ClientID != "" {
		t.Fatalf("file frame carried clientId %q; every client must render it", f.ClientID)
	}
}

func TestExpireIsBroadcastWhenTheSweeperEvicts(t *testing.T) {
	cfg := testConfig()
	cfg.FileTTL = time.Millisecond
	ts, hub := newTestServer(t, cfg)

	conn := dialWS(t, ts, cfg, nil)
	awaitFrame(t, conn, TypeSnapshot)

	meta, _, err := hub.AddBlob("gone.txt", "text/plain", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range hub.Sweep(time.Now().Add(time.Second)) {
		hub.Broadcast(f)
	}

	f := awaitFrame(t, conn, TypeExpire)
	var payload expirePayload
	if err := json.Unmarshal(f.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ID != meta.ID {
		t.Fatalf("expire id = %q, want %q", payload.ID, meta.ID)
	}
}

func TestPingIsAnswered(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	conn := dialWS(t, ts, cfg, nil)
	awaitFrame(t, conn, TypeSnapshot)

	sendFrame(t, conn, newFrame(TypePing, "client-a", 0, nil))
	awaitFrame(t, conn, TypePong)
}

func TestOversizeTextOverTheSocketIsRefused(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTextBytes = 64
	ts, hub := newTestServer(t, cfg)

	conn := dialWS(t, ts, cfg, nil)
	awaitFrame(t, conn, TypeSnapshot)

	sendFrame(t, conn, newFrame(TypeText, "client-a", 0, textPayload{Content: strings.Repeat("x", 200)}))
	awaitFrame(t, conn, TypeError)

	if hub.Text().Content != "" {
		t.Fatal("oversize text was stored anyway")
	}
}

// JSON escaping inflates a frame well past the length of its content, so a
// legal paste must not trip the socket's read limit.
func TestHeavilyEscapedTextNearTheLimitStillSyncs(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTextBytes = 2000
	ts, hub := newTestServer(t, cfg)

	conn := dialWS(t, ts, cfg, nil)
	awaitFrame(t, conn, TypeSnapshot)

	// Every character escapes to six bytes of JSON.
	content := strings.Repeat("\x01", 1900)
	sendFrame(t, conn, newFrame(TypeText, "client-a", 0, textPayload{Content: content}))

	awaitFrame(t, conn, TypeAck)
	if got := hub.Text().Content; got != content {
		t.Fatalf("stored %d bytes, want %d", len(got), len(content))
	}
}

func TestClientOriginatedFileFramesAreIgnored(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)

	conn := dialWS(t, ts, cfg, nil)
	awaitFrame(t, conn, TypeSnapshot)

	// A client must not be able to invent a download link for other devices.
	sendFrame(t, conn, newFrame(TypeFile, "client-a", 99, Blob{ID: "deadbeefdeadbeef", Name: "fake.txt"}))
	sendFrame(t, conn, newFrame(TypePing, "client-a", 0, nil))
	awaitFrame(t, conn, TypePong)

	if got := len(hub.Snapshot().Files); got != 0 {
		t.Fatalf("hub accepted a client-invented file: %d files", got)
	}
}

// The browser path: a session cookie plus an Origin that is configured. A
// browser cannot set X-API-Key on an upgrade, so this is the only way in.
func TestWebSocketWithCookieAndAllowedOriginSucceeds(t *testing.T) {
	cfg := testConfig()
	ts, hub := newTestServer(t, cfg)
	hub.SetText("waiting for the phone")

	res := login(t, ts, "hunter2")
	var session *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}

	header := http.Header{}
	header.Set("Origin", testOrigin)
	header.Set("Cookie", session.Name+"="+session.Value)

	conn := dialWS(t, ts, cfg, header)
	f := awaitFrame(t, conn, TypeSnapshot)

	var snap snapshotPayload
	if err := json.Unmarshal(f.Payload, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Text != "waiting for the phone" {
		t.Fatalf("snapshot text = %q", snap.Text)
	}
}

func TestWebSocketFromAForeignOriginIsRefused(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	res := login(t, ts, "hunter2")
	var session *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}

	// WebSockets are not subject to CORS: a page on another origin can open
	// one and the cookie rides along, so the handshake must check Origin.
	header := http.Header{}
	header.Set("Origin", "https://evil.example.net")
	header.Set("Cookie", session.Name+"="+session.Value)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, httpRes, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient: ts.Client(),
		HTTPHeader: header,
	})
	if err == nil {
		conn.CloseNow()
		t.Fatal("handshake from a foreign origin succeeded")
	}
	if httpRes != nil && httpRes.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", httpRes.StatusCode)
	}
}

func TestUnauthenticatedWebSocketIsRefused(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: ts.Client()})
	if err == nil {
		conn.CloseNow()
		t.Fatal("unauthenticated handshake succeeded")
	}
	if res != nil && res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
}
