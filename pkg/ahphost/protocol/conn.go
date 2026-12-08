package protocol

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// maxMessageBytes bounds one inbound JSON-RPC message.
	maxMessageBytes = 16 << 20
	// outboundQueue and outboundBytes bound what waits for a slow client;
	// past either the connection is closed and the client recovers with
	// reconnect.
	outboundQueue = 4096
	outboundBytes = 64 << 20
	writeTimeout  = 30 * time.Second
	// maxQueries bounds the queries of a connection running at once; past
	// it, queries are refused until one ends.
	maxQueries = 16
)

// conn is one client connection. Messages are handled in arrival order,
// queries aside; frames go out through a single writer.
type conn struct {
	ws     *websocket.Conn
	server *Server
	out    chan []byte
	queued atomic.Int64
	done   chan struct{}
	once   sync.Once
	// queries holds a slot per running query.
	queries chan struct{}
	running sync.WaitGroup

	// Owned by the read loop.
	clientID    string
	initialized bool
}

func newConn(ws *websocket.Conn, server *Server) *conn {
	return &conn{
		ws: ws, server: server, out: make(chan []byte, outboundQueue), done: make(chan struct{}),
		queries: make(chan struct{}, maxQueries),
	}
}

func (c *conn) send(frame []byte) {
	if c.queued.Add(int64(len(frame))) > outboundBytes {
		c.closeSlow()
		return
	}
	select {
	case <-c.done:
	case c.out <- frame:
	default:
		c.closeSlow()
	}
}

func (c *conn) closeSlow() {
	slog.Warn("Closing slow AHP client", "client_id", c.clientID)
	c.close()
}

func (c *conn) close() {
	c.once.Do(func() {
		close(c.done)
		_ = c.ws.Close()
	})
}

// closeAfterFlush closes the connection once the frames queued so far are written.
func (c *conn) closeAfterFlush() {
	select {
	case c.out <- nil:
	default:
		c.close()
	}
}

func (c *conn) reply(id json.RawMessage, result any) {
	frame, err := resultFrame(id, result)
	if err != nil {
		c.send(errorFrame(id, err))
		return
	}
	c.send(frame)
}

func (c *conn) replyError(id json.RawMessage, err error) {
	c.send(errorFrame(id, err))
}

// serve runs the connection until the client leaves or ctx ends.
func (c *conn) serve(ctx context.Context) {
	defer c.server.hub.drop(c)
	defer c.running.Wait()
	defer c.close()
	stop := context.AfterFunc(ctx, c.close)
	defer stop()

	go c.writeLoop()

	c.ws.SetReadLimit(maxMessageBytes)
	for {
		kind, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal(data, &msg); err != nil || msg.JSONRPC != "2.0" {
			c.replyError(nil, Errorf(-32700, "parse error"))
			continue
		}
		switch {
		case msg.isRequest():
			c.server.handleRequest(ctx, c, &msg)
		case msg.isNotification():
			c.server.handleNotification(ctx, c, &msg)
		}
		// Responses to server requests: this host sends none.
	}
}

// concurrently runs a query alongside what the connection reads next. It
// reports false, without waiting, when maxQueries already run: the read
// loop must go on to cancellations and confirmations.
func (c *conn) concurrently(query func()) bool {
	select {
	case c.queries <- struct{}{}:
	default:
		return false
	}
	c.running.Go(func() {
		defer func() { <-c.queries }()
		query()
	})
	return true
}

func (c *conn) writeLoop() {
	for {
		select {
		case <-c.done:
			return
		case frame := <-c.out:
			if frame == nil {
				c.close()
				return
			}
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.ws.WriteMessage(websocket.TextMessage, frame); err != nil {
				c.close()
				return
			}
			c.queued.Add(-int64(len(frame)))
		}
	}
}
