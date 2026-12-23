package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInvalidEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		line string
		code int
	}{
		{"{", CodeParseError},
		{"null", CodeInvalidRequest},
		{"{}", CodeInvalidRequest},
		{`{"jsonrpc":"1.0","id":1,"method":"initialize"}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":true,"method":"initialize"}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","method":12}`, CodeInvalidRequest},
	} {
		t.Run(tc.line, func(t *testing.T) {
			var out strings.Builder
			c := NewConn(&out)
			err := c.Serve(io.NopCloser(strings.NewReader(tc.line+"\n")), func(string, json.RawMessage) (any, error) {
				return nil, errors.New("invalid request dispatched")
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var msg incoming
			if json.Unmarshal([]byte(out.String()), &msg) != nil || msg.Error == nil || msg.Error.Code != tc.code {
				t.Fatalf("response %q, want error %d", out.String(), tc.code)
			}
		})
	}
}

func TestWriteFailureStopsServe(t *testing.T) {
	in, send := io.Pipe()
	defer send.Close()
	out, w := io.Pipe()
	out.Close()
	defer w.Close()
	c := NewConn(w)
	var called atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- c.Serve(in, func(string, json.RawMessage) (any, error) {
			return Reply{Then: func() { called.Store(true) }}, nil
		}, nil)
	}()
	if _, err := io.WriteString(send, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"test\"}\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) || called.Load() {
			t.Fatalf("Serve = %v, Then = %t", err, called.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("write error did not stop Serve")
	}
}

func TestPendingCallsOnDisconnect(t *testing.T) {
	in, send := io.Pipe()
	out, w := io.Pipe()
	defer out.Close()
	defer w.Close()
	c := NewConn(w)
	go func() { _ = c.Serve(in, nil, nil) }()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- c.Call(context.Background(), "permission", nil, nil) }()
	}
	reader := bufio.NewReader(out)
	for range 2 {
		if _, err := reader.ReadBytes('\n'); err != nil {
			t.Fatal(err)
		}
	}
	send.Close()
	for range 2 {
		if err := <-results; !errors.Is(err, ErrClosed) {
			t.Fatalf("pending call: %v", err)
		}
	}
	out.Close()
	if err := c.Notify("update", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("post-close notification: %v", err)
	}
}
