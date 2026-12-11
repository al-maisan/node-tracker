package electrum

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

const (
	version = `{"jsonrpc":"2.0","id":1,"result":["electrs/0.12.1","1.4"]}` + "\n"
	tip     = `{"jsonrpc":"2.0","id":2,"result":{"height":979694,"hex":"00"}}` + "\n"
	notice  = `{"jsonrpc":"2.0","method":"blockchain.headers.subscribe","params":[{"height":979693,"hex":"00"}]}` + "\n"
)

// server is a fake Electrum server: it checks the two requests, then writes
// reply and keeps the connection open until the test ends.
func server(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
			go func() {
				r := bufio.NewReader(c)
				for _, m := range []string{`"id":1,"method":"server.version","params":["node-tracker","1.4"]`, `"id":2,"method":"blockchain.headers.subscribe"`} {
					l, err := r.ReadString('\n')
					if err != nil || !strings.Contains(l, m) {
						t.Errorf("request %q, %v; want %s", l, err, m)
						c.Close()
						return
					}
				}
				c.Write([]byte(reply))
			}()
		}
	}()
	return ln.Addr().String()
}

func dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func TestHeight(t *testing.T) {
	for _, tc := range []struct {
		name, reply, wantErr string
	}{
		{"ok", version + tip, ""},
		{"notification first", version + notice + tip, ""},
		{"unknown id", version + `{"jsonrpc":"2.0","id":7,"result":1}` + "\n" + tip, ""},
		{"version refused", `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"unsupported protocol version: 1.4"}}` + "\n", "electrum server.version: error 1: unsupported protocol version"},
		{"subscribe error", version + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"` + strings.Repeat("x", 300) + `"}}` + "\n", "error -32603: " + strings.Repeat("x", 200) + "…"},
		{"no height", version + `{"jsonrpc":"2.0","id":2,"result":{"hex":"00"}}` + "\n", "lacks height"},
		{"null result", version + `{"jsonrpc":"2.0","id":2,"result":null}` + "\n", "lacks height"},
		{"negative", version + `{"jsonrpc":"2.0","id":2,"result":{"height":-1}}` + "\n", "implausible height -1"},
		{"absurd", version + `{"jsonrpc":"2.0","id":2,"result":{"height":123456789012}}` + "\n", "implausible"},
		{"junk", "HTTP/1.1 400 Bad Request\r\n", "decode response"},
		{"oversized", strings.Repeat("x", maxLine+10) + "\n", "larger than 65536 bytes"},
		{"only notifications", version + strings.Repeat(notice, maxLines), "no answer to blockchain.headers.subscribe in 16 lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New("electrum:x", server(t, tc.reply), dial)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			h, err := c.Height(ctx)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || h.Blocks != 979694 || h.Headers != 979694 || h.Chain != "" {
				t.Fatalf("got %+v, %v", h, err)
			}
		})
	}
	if New("electrum:x", "a:1", dial).Name() != "electrum:x" {
		t.Error("Name")
	}
}

// The server closes the connection, or never answers: the call fails, the
// latter when ctx ends.
func TestHeightNoAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
	}()
	if _, err := New("e", ln.Addr().String(), dial).Height(ctx); err == nil || !strings.Contains(err.Error(), "electrum: read:") {
		t.Errorf("closed: err = %v", err)
	}

	silent := server(t, "")
	start := time.Now()
	short, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := New("e", silent, dial).Height(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("silent: err = %v, want deadline exceeded", err)
	}
	cancelled, cancel3 := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel3)
	if _, err := New("e", silent, dial).Height(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v, want canceled", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}

	refused := func(context.Context, string) (net.Conn, error) { return nil, errors.New("dial failed") }
	if _, err := New("e", "a:1", refused).Height(ctx); err == nil || err.Error() != "dial failed" {
		t.Errorf("dial: err = %v", err)
	}
}
