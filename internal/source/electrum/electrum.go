// Package electrum reads the chain tip from an Electrum server (electrs,
// Fulcrum, ElectrumX) the way wallets such as Sparrow connect to it:
// newline-delimited JSON-RPC over plain TCP, server.version first, then
// blockchain.headers.subscribe, whose height is the server's tip.
package electrum

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/al-maisan/node-tracker/internal/source"
)

const (
	maxLine  = 64 << 10 // longest response line; a header is ~200 bytes
	maxLines = 16       // lines read before giving up on the answer
	maxMsg   = 200      // longest server error message shown
)

// Both requests go out at once; the server answers them in order.
var requests = []byte(`{"jsonrpc":"2.0","id":1,"method":"server.version","params":["node-tracker","1.4"]}` + "\n" +
	`{"jsonrpc":"2.0","id":2,"method":"blockchain.headers.subscribe","params":[]}` + "\n")

// Dialer opens a TCP connection to addr (host:port).
type Dialer func(ctx context.Context, addr string) (net.Conn, error)

// Client is an Electrum protocol client.
type Client struct {
	name string
	addr string
	dial Dialer
}

// New returns a client for the server at addr (host:port), reached with dial.
func New(name, addr string, dial Dialer) *Client {
	return &Client{name: name, addr: addr, dial: dial}
}

func (c *Client) Name() string { return c.name }

// RPCError is an error the server returned for a request.
type RPCError struct {
	Method  string
	Code    int
	Message string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("electrum %s: error %d: %s", e.Method, e.Code, e.Message)
}

type response struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Height implements source.Source.
func (c *Client) Height(ctx context.Context) (source.Height, error) {
	conn, err := c.dial(ctx, c.addr)
	if err != nil {
		return source.Height{}, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	h, err := exchange(conn)
	if err != nil {
		if cerr := ctxErr(ctx); cerr != nil {
			return source.Height{}, fmt.Errorf("electrum: %w", cerr)
		}
	}
	return h, err
}

// ctxErr is ctx.Err(), or DeadlineExceeded once ctx's deadline has passed:
// the connection's deadline, set to it, may fire before ctx notices.
func ctxErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return context.DeadlineExceeded
	}
	return nil
}

func exchange(conn net.Conn) (source.Height, error) {
	if _, err := conn.Write(requests); err != nil {
		return source.Height{}, fmt.Errorf("electrum: send: %w", err)
	}
	r := bufio.NewReaderSize(conn, maxLine)
	for range maxLines {
		line, err := r.ReadSlice('\n')
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			return source.Height{}, fmt.Errorf("electrum: response line larger than %d bytes", maxLine)
		case err != nil:
			return source.Height{}, fmt.Errorf("electrum: read: %w", err)
		}
		var resp response
		if err := json.Unmarshal(line, &resp); err != nil {
			return source.Height{}, fmt.Errorf("electrum: decode response: %w", err)
		}
		if resp.ID == nil || *resp.ID != 1 && *resp.ID != 2 {
			continue // a notification, or not ours
		}
		method := map[int]string{1: "server.version", 2: "blockchain.headers.subscribe"}[*resp.ID]
		if resp.Error != nil {
			return source.Height{}, &RPCError{method, resp.Error.Code, clip(resp.Error.Message)}
		}
		if *resp.ID == 1 {
			continue
		}
		var tip struct {
			Height *int64 `json:"height"`
		}
		if err := json.Unmarshal(resp.Result, &tip); err != nil || tip.Height == nil {
			return source.Height{}, errors.New("electrum: blockchain.headers.subscribe: response lacks height")
		}
		n, err := source.Check(*tip.Height)
		if err != nil {
			return source.Height{}, err
		}
		return source.Height{Blocks: n, Headers: n}, nil
	}
	return source.Height{}, fmt.Errorf("electrum: no answer to blockchain.headers.subscribe in %d lines", maxLines)
}

// clip cuts s, which comes from the server, to maxMsg bytes.
func clip(s string) string {
	if len(s) > maxMsg {
		return s[:maxMsg] + "…"
	}
	return s
}
