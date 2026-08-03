package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"
)

var (
	// ErrStorageFull means accepting these bytes would breach MAX_TOTAL_BYTES.
	ErrStorageFull = errors.New("storage full")
	// ErrTextTooLarge means a text value exceeds MAX_TEXT_BYTES.
	ErrTextTooLarge = errors.New("text too large")
)

// tombstoneLimit bounds how many expired file IDs are remembered so that
// GET /api/file/{id} can answer 410 (aged out) rather than 404 (never
// existed). Bounded because the whole point of the service is that nothing
// grows without limit.
const tombstoneLimit = 1024

// tombstoneTTL is how long an expired ID is remembered.
const tombstoneTTL = 24 * time.Hour

// Hub owns all state. Every field is guarded by mu; nothing here is written to
// disk and nothing survives the process.
type Hub struct {
	cfg *Config

	mu       sync.RWMutex
	text     Entry
	history  []Entry
	files    map[string]*Blob
	bytes    int64
	clients  map[*Client]struct{}
	seq      uint64
	graves   map[string]time.Time
	graveIDs []string
}

// NewHub returns an empty hub.
func NewHub(cfg *Config) *Hub {
	return &Hub{
		cfg:     cfg,
		files:   make(map[string]*Blob),
		clients: make(map[*Client]struct{}),
		graves:  make(map[string]time.Time),
	}
}

// AddClient registers a connection and returns the snapshot frame it should
// receive first.
func (h *Hub) AddClient(c *Client) *Frame {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	snap := h.snapshotLocked()
	seq := h.seq
	h.mu.Unlock()
	return newFrame(TypeSnapshot, "", seq, snap)
}

// RemoveClient deregisters a connection. Safe to call more than once.
func (h *Hub) RemoveClient(c *Client) {
	h.mu.Lock()
	delete(h.clients, c)
	n := len(h.clients)
	h.mu.Unlock()
	slog.Debug("client disconnected", "clients", n)
}

// ClientCount returns the number of live connections.
func (h *Hub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// SetText replaces the current text, pushing the previous value onto the ring,
// and returns the newly assigned sequence number. The caller broadcasts.
func (h *Hub) SetText(content string) (uint64, Entry, error) {
	if int64(len(content)) > h.cfg.MaxTextBytes {
		return 0, Entry{}, ErrTextTooLarge
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if content == h.text.Content {
		// No state change, but the sender still deserves an ack against the
		// current sequence number.
		return h.seq, h.text, nil
	}

	if h.text.Content != "" && h.cfg.HistorySize > 0 {
		h.history = append(h.history, h.text)
		if len(h.history) > h.cfg.HistorySize {
			// Copy rather than reslice: reslicing keeps the dropped entry
			// alive in the backing array for as long as the ring lives.
			trimmed := make([]Entry, h.cfg.HistorySize)
			copy(trimmed, h.history[len(h.history)-h.cfg.HistorySize:])
			h.history = trimmed
		}
	}

	h.seq++
	h.text = Entry{Content: content, Seq: h.seq, CreatedAt: time.Now().UTC()}
	return h.seq, h.text, nil
}

// Text returns the current text entry.
func (h *Hub) Text() Entry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.text
}

// Snapshot returns the full current state.
func (h *Hub) Snapshot() snapshotPayload {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.snapshotLocked()
}

func (h *Hub) snapshotLocked() snapshotPayload {
	history := make([]Entry, len(h.history))
	copy(history, h.history)

	files := make([]Blob, 0, len(h.files))
	for _, b := range h.files {
		files = append(files, b.meta())
	}
	sort.Slice(files, func(i, j int) bool { return files[i].CreatedAt.Before(files[j].CreatedAt) })

	return snapshotPayload{
		Text:    h.text.Content,
		History: history,
		Files:   files,
		Seq:     h.seq,
	}
}

// Remaining reports how many more bytes of file data can be accepted.
func (h *Hub) Remaining() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cfg.MaxTotalBytes - h.bytes
}

// Bytes reports the total size of all live blobs.
func (h *Hub) Bytes() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.bytes
}

// OldestFile returns the blob closest to expiry, for the 507 message.
func (h *Hub) OldestFile() (Blob, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	var oldest *Blob
	for _, b := range h.files {
		if oldest == nil || b.ExpiresAt.Before(oldest.ExpiresAt) {
			oldest = b
		}
	}
	if oldest == nil {
		return Blob{}, false
	}
	return oldest.meta(), true
}

// AddBlob takes ownership of data and stores it until it expires. The total
// cap is rechecked here under the lock, because two uploads that each fit
// individually can still overflow together.
func (h *Hub) AddBlob(name, mime string, data []byte) (Blob, uint64, error) {
	id, err := newBlobID()
	if err != nil {
		return Blob{}, 0, err
	}

	now := time.Now().UTC()
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.bytes+int64(len(data)) > h.cfg.MaxTotalBytes {
		return Blob{}, 0, ErrStorageFull
	}

	b := &Blob{
		ID:        id,
		Name:      name,
		MIME:      mime,
		Data:      data,
		Size:      int64(len(data)),
		CreatedAt: now,
		ExpiresAt: now.Add(h.cfg.FileTTL),
	}
	h.files[id] = b
	h.bytes += b.Size
	h.seq++

	return b.meta(), h.seq, nil
}

// blobStatus is the outcome of a lookup by ID.
type blobStatus int

const (
	blobFound blobStatus = iota
	blobExpired
	blobUnknown
)

// Blob looks up a file by ID. Expiry is checked against the clock as well as
// the map, so a file that aged out between sweeps is not served.
func (h *Hub) Blob(id string) (*Blob, blobStatus) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if b, ok := h.files[id]; ok {
		if time.Now().After(b.ExpiresAt) {
			return nil, blobExpired
		}
		return b, blobFound
	}
	if _, ok := h.graves[id]; ok {
		return nil, blobExpired
	}
	return nil, blobUnknown
}

// Sweep evicts expired blobs and returns one expire frame per eviction. The
// caller broadcasts them; broadcasting from here would mean holding the lock
// across a send.
func (h *Hub) Sweep(now time.Time) []*Frame {
	h.mu.Lock()

	var frames []*Frame
	var freed int64
	for id, b := range h.files {
		if now.Before(b.ExpiresAt) {
			continue
		}
		delete(h.files, id)
		h.bytes -= b.Size
		freed += b.Size
		// Dropping the map entry is enough for the GC to reclaim the bytes.
		// The Blob itself is left alone: a download that is already streaming
		// holds a pointer to it, and clearing Data here would race with that
		// read for no benefit -- it only delays collection until the response
		// finishes, which is exactly the right behaviour.
		h.seq++
		h.buryLocked(id, now)
		frames = append(frames, newFrame(TypeExpire, "", h.seq, expirePayload{ID: id}))
	}
	h.pruneGravesLocked(now)

	h.mu.Unlock()

	if freed > 0 {
		// Go does not necessarily return freed pages to the OS promptly, which
		// makes RSS look alarming after a large upload has aged out and can
		// trip the container memory limit for no reason.
		debug.FreeOSMemory()
		slog.Info("swept expired files", "count", len(frames), "bytes", freed)
	}
	return frames
}

func (h *Hub) buryLocked(id string, now time.Time) {
	h.graves[id] = now
	h.graveIDs = append(h.graveIDs, id)
	for len(h.graveIDs) > tombstoneLimit {
		delete(h.graves, h.graveIDs[0])
		h.graveIDs = h.graveIDs[1:]
	}
}

func (h *Hub) pruneGravesLocked(now time.Time) {
	cut := 0
	for _, id := range h.graveIDs {
		if t, ok := h.graves[id]; ok && now.Sub(t) < tombstoneTTL {
			break
		}
		delete(h.graves, id)
		cut++
	}
	if cut > 0 {
		h.graveIDs = append([]string(nil), h.graveIDs[cut:]...)
	}
}

// NextSeq bumps and returns the sequence counter, for state changes that do
// not go through one of the mutators above.
func (h *Hub) NextSeq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	return h.seq
}

// Seq returns the current sequence number.
func (h *Hub) Seq() uint64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.seq
}

// Broadcast sends a frame to every connected client, including the client
// named in ClientID. Echo suppression happens in the browser, which is what
// keeps a client's own keystrokes from being overwritten by their round trip.
func (h *Hub) Broadcast(f *Frame) {
	b, err := json.Marshal(f)
	if err != nil {
		slog.Error("marshal broadcast frame", "type", f.Type, "err", err)
		return
	}

	h.mu.RLock()
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.Send(b)
	}
}

// CloseAll disconnects every client, for shutdown.
func (h *Hub) CloseAll() {
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.CloseWith(statusGoingAway, "server shutting down")
	}
}

// meta returns a copy without the bytes, safe to hand out and marshal.
func (b *Blob) meta() Blob {
	m := *b
	m.Data = nil
	return m
}

func newBlobID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}
