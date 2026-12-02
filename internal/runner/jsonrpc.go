package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// rpcConn is a JSON-RPC 2.0 connection over an agent's stdin/stdout, one
// message per line. Notifications arrive in order on the reading goroutine.
type rpcConn struct {
	mu      sync.Mutex
	w       io.Writer
	next    int64
	waiting map[string]chan rpcMsg
	done    chan struct{} // the agent's output ended

	notify  func(method string, params json.RawMessage)
	request func(method string, params json.RawMessage) any // answer to a request of the agent; nil = not supported
	raw     func(line string)                               // output that is not JSON-RPC
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

var errAgentGone = errors.New("the agent process ended")

func newRPC(w io.Writer) *rpcConn {
	return &rpcConn{w: w, waiting: map[string]chan rpcMsg{}, done: make(chan struct{})}
}

func (c *rpcConn) write(m map[string]any) error {
	m["jsonrpc"] = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.w.Write(append(b, '\n'))
	return err
}

// start sends a request; the channel gets its response (closed if the agent ends).
func (c *rpcConn) start(method string, params any) <-chan rpcMsg {
	ch := make(chan rpcMsg, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	if c.waiting == nil {
		c.mu.Unlock()
		close(ch)
		return ch
	}
	c.waiting[fmt.Sprint(id)] = ch
	c.mu.Unlock()
	c.write(map[string]any{"id": id, "method": method, "params": params})
	return ch
}

// call waits for the response.
func (c *rpcConn) call(method string, params, out any) error {
	return finishCall(<-c.start(method, params), out)
}

func finishCall(m rpcMsg, out any) error {
	switch {
	case m.Error != nil:
		return m.Error
	case m.ID == nil:
		return errAgentGone
	case out != nil:
		return json.Unmarshal(m.Result, out)
	}
	return nil
}

// read handles the agent's output until it ends.
func (c *rpcConn) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			c.line(line)
		}
		if err != nil {
			break
		}
	}
	c.mu.Lock()
	for _, ch := range c.waiting {
		close(ch)
	}
	c.waiting = nil
	c.mu.Unlock()
	close(c.done)
}

func (c *rpcConn) line(line []byte) {
	var m rpcMsg
	err := json.Unmarshal(line, &m)
	if i := bytes.IndexByte(line, '{'); err != nil && i > 0 { // terminal control sequences in front
		err = json.Unmarshal(line[i:], &m)
	}
	if err != nil || (m.Method == "" && m.ID == nil) {
		if c.raw != nil {
			c.raw(string(line))
		}
		return
	}
	switch {
	case m.Method == "":
		c.mu.Lock()
		ch := c.waiting[string(m.ID)]
		delete(c.waiting, string(m.ID))
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	case m.ID != nil:
		var res any
		if c.request != nil {
			res = c.request(m.Method, m.Params)
		}
		if res == nil {
			c.write(map[string]any{"id": m.ID, "error": rpcError{Code: -32601, Message: "not supported"}})
		} else {
			c.write(map[string]any{"id": m.ID, "result": res})
		}
	case c.notify != nil:
		c.notify(m.Method, m.Params)
	}
}
