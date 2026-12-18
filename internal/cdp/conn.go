package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// idleTTL is how long a pooled websocket may sit unused before it is closed.
// It is a variable so tests can shorten it.
var idleTTL = 60 * time.Second

// maxMessage bounds one DevTools message. Element lists and large eval
// results can be big, and the websocket default (32 KiB) is far too small.
const maxMessage = 256 << 20

var errConnClosed = errors.New("connection closed")

// conn is one DevTools websocket bound to one page target. A read loop routes
// responses to waiting calls by message id; events (id 0) are dropped.
type conn struct {
	client *Client
	tabID  string
	ws     *websocket.Conn

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan reply
	dead    bool
	idle    *time.Timer
}

type reply struct {
	result json.RawMessage
	err    error
}

type wireMsg struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// conn returns a pooled websocket for the tab, dialing one if needed.
func (c *Client) conn(ctx context.Context, tabID string) (*conn, error) {
	c.mu.Lock()
	if cn := c.pool[tabID]; cn != nil && !cn.isDead() {
		cn.touch()
		c.mu.Unlock()
		return cn, nil
	}
	c.mu.Unlock()

	cn, err := c.dial(ctx, tabID)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if old := c.pool[tabID]; old != nil && !old.isDead() {
		// Another call dialed the same tab first; keep its socket.
		c.mu.Unlock()
		cn.close()
		old.touch()
		return old, nil
	}
	c.pool[tabID] = cn
	c.mu.Unlock()
	return cn, nil
}

func (c *Client) dial(ctx context.Context, tabID string) (*conn, error) {
	// Chrome serves the page socket at this path on the same port as /json.
	u := fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", c.port, tabID)
	ws, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		return nil, fmt.Errorf("cdp: dial tab %s: %w", tabID, err)
	}
	ws.SetReadLimit(maxMessage)
	cn := &conn{
		client:  c,
		tabID:   tabID,
		ws:      ws,
		pending: map[int64]chan reply{},
	}
	cn.idle = time.AfterFunc(idleTTL, func() { c.drop(tabID, cn) })
	go cn.readLoop()
	return cn, nil
}

// drop removes cn from the pool (if it is still the pooled socket for tabID)
// and closes it.
func (c *Client) drop(tabID string, cn *conn) {
	c.mu.Lock()
	if c.pool[tabID] == cn {
		delete(c.pool, tabID)
	}
	c.mu.Unlock()
	cn.close()
}

func (cn *conn) touch() {
	cn.idle.Reset(idleTTL)
}

func (cn *conn) isDead() bool {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	return cn.dead
}

// close fails every pending call and closes the socket. It is idempotent.
func (cn *conn) close() {
	cn.mu.Lock()
	if cn.dead {
		cn.mu.Unlock()
		return
	}
	cn.dead = true
	for id, ch := range cn.pending {
		ch <- reply{err: errConnClosed}
		delete(cn.pending, id)
	}
	cn.mu.Unlock()
	cn.idle.Stop()
	_ = cn.ws.CloseNow()
}

func (cn *conn) readLoop() {
	for {
		_, data, err := cn.ws.Read(context.Background())
		if err != nil {
			cn.client.drop(cn.tabID, cn)
			return
		}
		var m wireMsg
		if json.Unmarshal(data, &m) != nil || m.ID == 0 {
			continue // malformed or an event
		}
		cn.mu.Lock()
		ch, ok := cn.pending[m.ID]
		delete(cn.pending, m.ID)
		cn.mu.Unlock()
		if !ok {
			continue // caller gave up (timeout); drop the late reply
		}
		if m.Error != nil {
			ch <- reply{err: fmt.Errorf("%s (code %d)", m.Error.Message, m.Error.Code)}
		} else {
			ch <- reply{result: m.Result}
		}
	}
}

// call sends one command and waits for its response or ctx.
func (cn *conn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	cn.mu.Lock()
	if cn.dead {
		cn.mu.Unlock()
		return nil, errConnClosed
	}
	cn.nextID++
	id := cn.nextID
	ch := make(chan reply, 1)
	cn.pending[id] = ch
	cn.mu.Unlock()

	body, err := json.Marshal(struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{id, method, params})
	if err != nil {
		cn.forget(id)
		return nil, fmt.Errorf("cdp %s: encode: %w", method, err)
	}

	cn.writeMu.Lock()
	err = cn.ws.Write(ctx, websocket.MessageText, body)
	cn.writeMu.Unlock()
	if err != nil {
		cn.forget(id)
		return nil, fmt.Errorf("cdp %s: write: %w", method, err)
	}

	select {
	case r := <-ch:
		if r.err != nil {
			return nil, fmt.Errorf("cdp %s: %w", method, r.err)
		}
		return r.result, nil
	case <-ctx.Done():
		cn.forget(id)
		return nil, fmt.Errorf("cdp %s: %w", method, ctx.Err())
	}
}

func (cn *conn) forget(id int64) {
	cn.mu.Lock()
	delete(cn.pending, id)
	cn.mu.Unlock()
}

// call runs one command on a tab's pooled socket. Calls without a deadline
// get defaultTimeout.
func (c *Client) call(ctx context.Context, tabID, method string, params any) (json.RawMessage, error) {
	ctx, cancel := withDefaultTimeout(ctx)
	defer cancel()
	cn, err := c.conn(ctx, tabID)
	if err != nil {
		return nil, err
	}
	return cn.call(ctx, method, params)
}
