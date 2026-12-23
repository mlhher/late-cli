// Package acp implements the stdio transport of the Agent Client Protocol:
// newline-delimited JSON-RPC 2.0 in both directions.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// JSON-RPC error codes used by ACP.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// maxMessageBytes bounds one protocol line. Prompts can carry whole files.
const maxMessageBytes = 64 << 20

// ErrClosed is returned by Call when the peer disconnects before answering.
var ErrClosed = errors.New("acp: connection closed")

// Error is a JSON-RPC error object.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

// Errorf builds an Error with the given code.
func Errorf(code int, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

type incoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

type reply struct {
	result json.RawMessage
	err    error
}

// Reply is a request result with work to run once the response is written,
// such as notifications that must not precede it.
type Reply struct {
	Result any
	Then   func()
}

// Work runs after the request has been admitted in wire order. The reader
// stays free to process cancellations and permission responses.
type Work func() (any, error)

// RequestHandler must return promptly. It may return Work or a Reply.
type RequestHandler func(method string, params json.RawMessage) (any, error)

// NotificationHandler receives one notification. It runs on the reader
// goroutine, so it must not block.
type NotificationHandler func(method string, params json.RawMessage)

// Conn is one ACP connection. Writes are serialized.
type Conn struct {
	wmu sync.Mutex
	out io.Writer

	mu      sync.Mutex
	nextID  int
	pending map[string]chan reply
	ctx     context.Context
	cancel  context.CancelCauseFunc
}

func NewConn(out io.Writer) *Conn {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Conn{out: out, pending: make(map[string]chan reply), ctx: ctx, cancel: cancel}
}

func (c *Conn) Context() context.Context { return c.ctx }
func (c *Conn) Done() <-chan struct{}    { return c.ctx.Done() }
func (c *Conn) Close()                   { c.cancel(ErrClosed) }

// Serve admits requests in order. A failed write interrupts the reader even
// when the peer has left its input pipe open.
func (c *Conn) Serve(in io.ReadCloser, onRequest RequestHandler, onNotification NotificationHandler) error {
	stop := context.AfterFunc(c.ctx, func() { _ = in.Close() })
	defer stop()
	var work sync.WaitGroup
	defer work.Wait()
	defer c.Close()
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), maxMessageBytes)
	for sc.Scan() && c.ctx.Err() == nil {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg incoming
		err := json.Unmarshal(line, &msg)
		hasID := len(msg.ID) > 0
		validID := !hasID || msg.ID[0] == '"' || msg.ID[0] == '-' || (msg.ID[0] >= '0' && msg.ID[0] <= '9')
		isResponse := msg.Method == "" && hasID && (msg.Result != nil) != (msg.Error != nil)
		if err != nil || msg.JSONRPC != "2.0" || !validID || (!isResponse && (msg.Method == "" || msg.Result != nil || msg.Error != nil)) {
			rpcErr := Errorf(CodeInvalidRequest, "invalid JSON-RPC request")
			if err != nil && !json.Valid(line) {
				rpcErr = Errorf(CodeParseError, "invalid JSON")
			}
			if err := c.respond(json.RawMessage("null"), nil, rpcErr); err != nil {
				return err
			}
			continue
		}
		switch {
		case isResponse:
			c.deliver(msg)
		case !hasID:
			onNotification(msg.Method, msg.Params)
		default:
			result, err := onRequest(msg.Method, msg.Params)
			if run, ok := result.(Work); ok && err == nil {
				work.Go(func() {
					result, err := run()
					c.answer(msg.ID, result, err)
				})
			} else {
				c.answer(msg.ID, result, err)
			}
		}
	}
	if err := context.Cause(c.ctx); err != nil && !errors.Is(err, ErrClosed) {
		return err
	}
	if c.ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}

func (c *Conn) answer(id json.RawMessage, result any, err error) {
	r, ok := result.(Reply)
	if !ok {
		r.Result = result
	}
	if c.respond(id, r.Result, err) == nil && err == nil && r.Then != nil {
		r.Then()
	}
}

func (c *Conn) deliver(msg incoming) {
	c.mu.Lock()
	ch, ok := c.pending[string(msg.ID)]
	delete(c.pending, string(msg.ID))
	c.mu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		ch <- reply{err: msg.Error}
		return
	}
	ch <- reply{result: msg.Result}
}

func (c *Conn) respond(id json.RawMessage, result any, err error) error {
	if err == nil {
		if result == nil {
			result = struct{}{}
		}
		return c.write(struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  any             `json:"result"`
		}{"2.0", id, result})
	}
	var rpcErr *Error
	if !errors.As(err, &rpcErr) {
		rpcErr = &Error{Code: CodeInternalError, Message: err.Error()}
	}
	return c.write(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *Error          `json:"error"`
	}{"2.0", id, rpcErr})
}

// Notify sends a notification.
func (c *Conn) Notify(method string, params any) error {
	return c.write(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{"2.0", method, params})
}

// Call sends a request and decodes the result into result. It returns
// ctx.Err() if ctx ends first and ErrClosed if the peer disconnects.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	ch := make(chan reply, 1)
	c.mu.Lock()
	c.nextID++
	id := fmt.Sprintf("%q", fmt.Sprintf("late-%d", c.nextID))
	c.pending[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	err := c.write(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  any             `json:"params"`
	}{"2.0", json.RawMessage(id), method, params})
	if err != nil {
		forget()
		return err
	}

	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(r.result, result)
	case <-ctx.Done():
		forget()
		return ctx.Err()
	case <-c.Done():
		forget()
		return ErrClosed
	}
}

func (c *Conn) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	n, err := c.out.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		c.cancel(err)
	}
	return err
}
