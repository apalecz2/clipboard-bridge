package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestHubUnderConcurrentLoad hammers every mutator at once. It will not prove
// the absence of races on its own (the race detector needs cgo, which the
// build image does not have), but it does catch lock-ordering deadlocks and
// accounting that drifts under contention.
func TestHubUnderConcurrentLoad(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTotalBytes = 1 << 20
	cfg.FileTTL = 50 * time.Millisecond
	h := NewHub(cfg)

	const workers = 16
	const iterations = 60

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				switch i % 5 {
				case 0:
					h.SetText(fmt.Sprintf("worker %d iteration %d", id, i))
				case 1:
					h.AddBlob("f.bin", "application/octet-stream", make([]byte, 512))
				case 2:
					h.Snapshot()
				case 3:
					h.Sweep(time.Now())
				case 4:
					h.Broadcast(newFrame(TypeText, "x", h.Seq(), textPayload{Content: "ping"}))
				}
			}
		}(w)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("hub deadlocked under concurrent load")
	}

	// Byte accounting must still match what is actually held.
	h.Sweep(time.Now().Add(time.Hour))
	if got := h.Bytes(); got != 0 {
		t.Fatalf("bytes = %d after sweeping everything, want 0", got)
	}

	snap := h.Snapshot()
	if len(snap.Files) != 0 {
		t.Fatalf("files remain after a full sweep: %d", len(snap.Files))
	}
	if len(snap.History) > cfg.HistorySize {
		t.Fatalf("history overran its cap: %d > %d", len(snap.History), cfg.HistorySize)
	}
	if snap.Seq == 0 {
		t.Fatal("sequence never advanced")
	}
}

// A client that has stopped reading must be disconnected, not allowed to hold
// up the broadcast loop for everyone else.
func TestStalledClientIsDroppedAndDoesNotBlockTheHub(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTextBytes = 1 << 20
	ts, hub := newTestServer(t, cfg)

	// This client reads its snapshot and then stops reading entirely.
	stalled := dialWS(t, ts, cfg, nil)
	awaitFrame(t, stalled, TypeSnapshot)

	// A second client keeps reading, and must keep receiving throughout.
	// The library defaults to a 32 KiB read limit on the client side, which
	// the deliberately large test payload below would trip.
	healthy := dialWS(t, ts, cfg, nil)
	healthy.SetReadLimit(1 << 20)
	awaitFrame(t, healthy, TypeSnapshot)

	received := make(chan struct{}, 1)
	go func() {
		for {
			f := readFrameNoFatal(healthy)
			if f == nil {
				return
			}
			if f.Type == TypeText {
				select {
				case received <- struct{}{}:
				default:
				}
			}
		}
	}()

	// Big enough that the OS socket buffer fills and the stalled client's send
	// queue backs up past its 16 slots.
	payload := strings.Repeat("y", 64<<10)

	broadcastsDone := make(chan struct{})
	go func() {
		defer close(broadcastsDone)
		for i := 0; i < 400; i++ {
			hub.Broadcast(newFrame(TypeText, "sender", uint64(i+1), textPayload{Content: payload}))
		}
	}()

	select {
	case <-broadcastsDone:
	case <-time.After(30 * time.Second):
		t.Fatal("a stalled client blocked the broadcast loop")
	}

	select {
	case <-received:
	case <-time.After(15 * time.Second):
		t.Fatal("the healthy client stopped receiving while another client stalled")
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if hub.ClientCount() <= 1 {
			return
		}
		hub.Broadcast(newFrame(TypeText, "sender", 9999, textPayload{Content: payload}))
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("stalled client was never dropped; %d clients still registered", hub.ClientCount())
}
