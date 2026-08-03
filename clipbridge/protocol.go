package main

import (
	"encoding/json"
	"time"
)

// Frame is the envelope for every WebSocket message in both directions.
type Frame struct {
	Type     string          `json:"type"`
	ClientID string          `json:"clientId,omitempty"`
	Seq      uint64          `json:"seq"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

// Frame types.
const (
	TypeText     = "text"
	TypeFile     = "file"
	TypeExpire   = "expire"
	TypeSnapshot = "snapshot"
	TypeAck      = "ack"
	TypeError    = "error"
	TypePing     = "ping"
	TypePong     = "pong"
)

// Entry is one text value: the current one, or one rung of the history ring.
type Entry struct {
	Content   string    `json:"content"`
	Seq       uint64    `json:"seq"`
	CreatedAt time.Time `json:"createdAt"`
}

// Blob is an uploaded file held entirely in memory. It is immutable once
// stored, so a download already in flight can keep reading its bytes after the
// sweeper has dropped it from the map. Data is never serialized; the bytes
// only leave via GET /api/file/{id}.
type Blob struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	MIME      string    `json:"mime"`
	Data      []byte    `json:"-"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type textPayload struct {
	Content string `json:"content"`
}

type expirePayload struct {
	ID string `json:"id"`
}

type ackPayload struct {
	Seq uint64 `json:"seq"`
}

type errorPayload struct {
	Message string `json:"message"`
}

// snapshotPayload is the full state a client needs on connect, so a freshly
// opened tab is in sync without a second round trip.
type snapshotPayload struct {
	Text    string  `json:"text"`
	History []Entry `json:"history"`
	Files   []Blob  `json:"files"`
	Seq     uint64  `json:"seq"`
}

// newFrame builds a frame, marshalling the payload. A payload that cannot be
// marshalled is a programming error, so the frame is emitted without one
// rather than propagating an error through every call site.
func newFrame(typ, clientID string, seq uint64, payload any) *Frame {
	f := &Frame{Type: typ, ClientID: clientID, Seq: seq}
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			f.Payload = b
		}
	}
	return f
}
