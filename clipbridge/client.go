package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// sendBuffer is how many messages may queue for one client before it is
	// considered stalled. A blocked reader must never block the hub.
	sendBuffer = 16

	// pingInterval keeps the Cloudflare tunnel from reaping an idle
	// connection, and surfaces sockets that died without a FIN.
	pingInterval = 30 * time.Second

	writeTimeout = 10 * time.Second
	pingTimeout  = 10 * time.Second

	statusGoingAway = websocket.StatusGoingAway
)

// Client is one WebSocket connection.
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte

	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
}

// NewClient wraps an accepted connection.
func NewClient(ctx context.Context, hub *Hub, conn *websocket.Conn) *Client {
	ctx, cancel := context.WithCancel(ctx)
	return &Client{
		hub:    hub,
		conn:   conn,
		send:   make(chan []byte, sendBuffer),
		ctx:    ctx,
		cancel: cancel,
	}
}

// Send queues a message. If the client's buffer is full it is disconnected
// rather than allowed to apply backpressure to the broadcast loop.
func (c *Client) Send(b []byte) {
	select {
	case c.send <- b:
	case <-c.ctx.Done():
	default:
		slog.Warn("disconnecting slow client", "buffered", len(c.send))
		c.CloseWith(websocket.StatusPolicyViolation, "client too slow")
	}
}

// SendFrame marshals and queues a frame.
func (c *Client) SendFrame(f *Frame) {
	b, err := json.Marshal(f)
	if err != nil {
		slog.Error("marshal frame", "type", f.Type, "err", err)
		return
	}
	c.Send(b)
}

// CloseWith tears the connection down once, whatever calls it first.
func (c *Client) CloseWith(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.cancel()
		// Best effort: the peer may already be gone.
		_ = c.conn.Close(code, reason)
	})
}

// Run pumps the connection until it dies. It returns when the client is gone.
func (c *Client) Run(maxMessage int64) {
	defer c.cancel()
	defer c.hub.RemoveClient(c)

	c.conn.SetReadLimit(maxMessage)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c.writeLoop() }()
	go func() { defer wg.Done(); c.pingLoop() }()

	c.readLoop()
	// A close for any other reason already ran; this one is the no-op that
	// covers the peer simply going away.
	c.CloseWith(websocket.StatusNormalClosure, "")
	wg.Wait()
}

func (c *Client) writeLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case msg := <-c.send:
			ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
			err := c.conn.Write(ctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				c.CloseWith(websocket.StatusInternalError, "write failed")
				return
			}
		}
	}
}

func (c *Client) pingLoop() {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(c.ctx, pingTimeout)
			err := c.conn.Ping(ctx)
			cancel()
			if err != nil {
				c.CloseWith(statusGoingAway, "ping failed")
				return
			}
		}
	}
}

func (c *Client) readLoop() {
	for {
		typ, data, err := c.conn.Read(c.ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) && websocket.CloseStatus(err) == -1 {
				slog.Debug("websocket read ended", "err", err)
			}
			return
		}
		if typ != websocket.MessageText {
			continue
		}

		var f Frame
		if err := json.Unmarshal(data, &f); err != nil {
			c.SendFrame(newFrame(TypeError, "", c.hub.Seq(), errorPayload{Message: "malformed frame"}))
			continue
		}
		c.handle(&f)
	}
}

func (c *Client) handle(f *Frame) {
	switch f.Type {
	case TypePing:
		c.SendFrame(newFrame(TypePong, f.ClientID, c.hub.Seq(), nil))

	case TypeText:
		var p textPayload
		if len(f.Payload) > 0 {
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				c.SendFrame(newFrame(TypeError, "", c.hub.Seq(), errorPayload{Message: "malformed text payload"}))
				return
			}
		}
		seq, _, err := c.hub.SetText(p.Content)
		if err != nil {
			c.SendFrame(newFrame(TypeError, "", c.hub.Seq(), errorPayload{Message: "text too large"}))
			return
		}
		// Broadcast carries the sender's clientId so the sender can discard
		// the echo of what it just typed.
		c.hub.Broadcast(newFrame(TypeText, f.ClientID, seq, textPayload{Content: p.Content}))
		c.SendFrame(newFrame(TypeAck, f.ClientID, seq, ackPayload{Seq: seq}))

	default:
		// Files, expires, snapshots and acks are server-originated. Ignore
		// anything a client makes up.
		slog.Debug("ignoring client frame", "type", f.Type)
	}
}
