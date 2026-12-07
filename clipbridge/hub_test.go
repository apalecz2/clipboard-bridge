package main

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

func testConfig() *Config {
	sum := sha256.Sum256([]byte("hunter2"))
	return &Config{
		RequireLogin:   true,
		PasswordSHA256: hex.EncodeToString(sum[:]),
		SessionSecret:  []byte("test-secret-0123456789"),
		APIToken:       "test-token-0123456789",
		ListenAddr:     "127.0.0.1:0",
		AllowedOrigins: []string{"https://clip.example.com"},
		CookieSecure:   false,
		FileTTL:        300 * time.Second,
		SweepInterval:  30 * time.Second,
		MaxFileBytes:   1 << 20,
		MaxTotalBytes:  2 << 20,
		HistorySize:    3,
		MaxTextBytes:   1 << 16,
	}
}

func TestSetTextAssignsSequenceAndFillsRing(t *testing.T) {
	h := NewHub(testConfig())

	for _, s := range []string{"one", "two", "three"} {
		if _, _, err := h.SetText(s); err != nil {
			t.Fatalf("SetText(%q): %v", s, err)
		}
	}

	if got := h.Text().Content; got != "three" {
		t.Fatalf("current text = %q, want %q", got, "three")
	}
	if got := h.Seq(); got != 3 {
		t.Fatalf("seq = %d, want 3", got)
	}

	snap := h.Snapshot()
	if len(snap.History) != 2 {
		t.Fatalf("history length = %d, want 2", len(snap.History))
	}
	// Newest last.
	if snap.History[0].Content != "one" || snap.History[1].Content != "two" {
		t.Fatalf("history = %+v, want [one two]", snap.History)
	}
}

func TestHistoryIsCappedAtHistorySize(t *testing.T) {
	h := NewHub(testConfig()) // HISTORY_SIZE 3

	for _, s := range []string{"a", "b", "c", "d", "e", "f"} {
		if _, _, err := h.SetText(s); err != nil {
			t.Fatal(err)
		}
	}

	snap := h.Snapshot()
	if len(snap.History) != 3 {
		t.Fatalf("history length = %d, want 3", len(snap.History))
	}
	want := []string{"c", "d", "e"}
	for i, w := range want {
		if snap.History[i].Content != w {
			t.Fatalf("history[%d] = %q, want %q", i, snap.History[i].Content, w)
		}
	}
}

func TestSetTextIsIdempotentForUnchangedValue(t *testing.T) {
	h := NewHub(testConfig())

	seq1, _, _ := h.SetText("same")
	seq2, _, _ := h.SetText("same")

	if seq1 != seq2 {
		t.Fatalf("repeat set advanced seq: %d then %d", seq1, seq2)
	}
	if got := len(h.Snapshot().History); got != 0 {
		t.Fatalf("repeat set pushed history: %d entries", got)
	}
}

func TestSetTextRejectsOversizeValue(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTextBytes = 8
	h := NewHub(cfg)

	if _, _, err := h.SetText("more than eight bytes"); err != ErrTextTooLarge {
		t.Fatalf("err = %v, want ErrTextTooLarge", err)
	}
}

func TestAddBlobEnforcesTotalCap(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTotalBytes = 100
	h := NewHub(cfg)

	if _, _, err := h.AddBlob("a.bin", "application/octet-stream", make([]byte, 60)); err != nil {
		t.Fatalf("first blob: %v", err)
	}
	if _, _, err := h.AddBlob("b.bin", "application/octet-stream", make([]byte, 60)); err != ErrStorageFull {
		t.Fatalf("second blob err = %v, want ErrStorageFull", err)
	}
	if got := h.Bytes(); got != 60 {
		t.Fatalf("bytes = %d, want 60", got)
	}
	if got := h.Remaining(); got != 40 {
		t.Fatalf("remaining = %d, want 40", got)
	}
}

func TestSweepEvictsExpiredAndReturnsExpireFrames(t *testing.T) {
	cfg := testConfig()
	cfg.FileTTL = time.Millisecond
	h := NewHub(cfg)

	meta, _, err := h.AddBlob("gone.txt", "text/plain", []byte("bytes"))
	if err != nil {
		t.Fatal(err)
	}

	frames := h.Sweep(time.Now().Add(time.Second))
	if len(frames) != 1 {
		t.Fatalf("expire frames = %d, want 1", len(frames))
	}
	if frames[0].Type != TypeExpire {
		t.Fatalf("frame type = %q, want %q", frames[0].Type, TypeExpire)
	}
	if h.Bytes() != 0 {
		t.Fatalf("bytes after sweep = %d, want 0", h.Bytes())
	}

	// An ID that aged out must be distinguishable from one that never existed.
	if _, status := h.Blob(meta.ID); status != blobExpired {
		t.Fatalf("status for swept id = %v, want blobExpired", status)
	}
	if _, status := h.Blob("ffffffffffffffff"); status != blobUnknown {
		t.Fatalf("status for unknown id = %v, want blobUnknown", status)
	}
}

func TestBlobExpiresOnTheClockBetweenSweeps(t *testing.T) {
	cfg := testConfig()
	cfg.FileTTL = 10 * time.Millisecond
	h := NewHub(cfg)

	meta, _, err := h.AddBlob("soon.txt", "text/plain", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	// No sweep has run, but the file must not be served.
	if _, status := h.Blob(meta.ID); status != blobExpired {
		t.Fatalf("status = %v, want blobExpired", status)
	}
}

func TestOldestFileIsTheNextToFreeSpace(t *testing.T) {
	h := NewHub(testConfig())

	first, _, _ := h.AddBlob("first.bin", "application/octet-stream", []byte("aaa"))
	time.Sleep(2 * time.Millisecond)
	h.AddBlob("second.bin", "application/octet-stream", []byte("bbb"))

	oldest, ok := h.OldestFile()
	if !ok {
		t.Fatal("no oldest file")
	}
	if oldest.ID != first.ID {
		t.Fatalf("oldest = %q, want %q", oldest.Name, first.Name)
	}
	if oldest.Data != nil {
		t.Fatal("metadata copy leaked the bytes")
	}
}

func TestTombstonesAreBounded(t *testing.T) {
	cfg := testConfig()
	cfg.FileTTL = time.Nanosecond
	h := NewHub(cfg)

	for i := 0; i < tombstoneLimit+50; i++ {
		if _, _, err := h.AddBlob("f.bin", "application/octet-stream", []byte("x")); err != nil {
			t.Fatal(err)
		}
		h.Sweep(time.Now().Add(time.Second))
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.graves) > tombstoneLimit || len(h.graveIDs) > tombstoneLimit {
		t.Fatalf("tombstones unbounded: %d ids, %d entries", len(h.graveIDs), len(h.graves))
	}
}
