// Package socks opens TCP connections through a SOCKS5 proxy (RFC 1928):
// CONNECT without authentication. Host names go to the proxy unresolved,
// which .onion hosts need. HTTP sources use net/http's own SOCKS support;
// this is for sources that speak plain TCP.
package socks

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// replies are the RFC 1928 reply codes, in the words Go's net/http uses, so
// that explain recognises them.
var replies = map[byte]string{
	1: "general SOCKS server failure",
	2: "connection not allowed by ruleset",
	3: "network unreachable",
	4: "host unreachable",
	5: "connection refused",
	6: "TTL expired",
	7: "command not supported",
	8: "address type not supported",
}

// Dial connects to addr (host:port) through the SOCKS5 proxy at proxy
// (host:port). The handshake honours ctx; the returned connection has no
// deadline. Errors start with "socks connect tcp proxy->addr", as net/http's.
func Dial(ctx context.Context, proxy, addr string) (net.Conn, error) {
	c, err := dial(ctx, proxy, addr)
	if err != nil {
		return nil, fmt.Errorf("socks connect tcp %s->%s: %w", proxy, addr, err)
	}
	return c, nil
}

func dial(ctx context.Context, proxy, addr string) (net.Conn, error) {
	req, err := request(addr)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", proxy)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	if err := handshake(c, req); err != nil {
		stop()
		c.Close()
		if cerr := ctxErr(ctx); cerr != nil {
			return nil, cerr
		}
		return nil, err
	}
	if !stop() { // ctx ended during the handshake: the deadline is spoiled
		c.Close()
		return nil, ctx.Err()
	}
	c.SetDeadline(time.Time{})
	return c, nil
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

// request is the CONNECT request for addr: VER CMD RSV ATYP ADDR PORT.
func request(addr string) ([]byte, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return nil, fmt.Errorf("invalid port %q", port)
	}
	req := []byte{5, 1, 0}
	switch ip := net.ParseIP(host); {
	case ip.To4() != nil:
		req = append(append(req, 1), ip.To4()...)
	case ip != nil:
		req = append(append(req, 4), ip.To16()...)
	case host == "" || len(host) > 255:
		return nil, errors.New("invalid host name length")
	default:
		req = append(append(req, 3, byte(len(host))), host...)
	}
	return binary.BigEndian.AppendUint16(req, uint16(p)), nil
}

func handshake(c net.Conn, req []byte) error {
	// Greeting: VER NMETHODS METHODS, offering "no authentication" only.
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var b [4]byte
	if _, err := io.ReadFull(c, b[:2]); err != nil {
		return fmt.Errorf("read greeting reply: %w", err)
	}
	switch {
	case b[0] != 5:
		return errors.New("not a SOCKS5 proxy")
	case b[1] != 0:
		return errors.New("the proxy requires authentication, which is not supported")
	}
	if _, err := c.Write(req); err != nil {
		return err
	}
	// Reply: VER REP RSV ATYP BND.ADDR BND.PORT.
	if _, err := io.ReadFull(c, b[:4]); err != nil {
		return fmt.Errorf("read reply: %w", err)
	}
	if b[0] != 5 {
		return errors.New("not a SOCKS5 proxy")
	}
	if b[1] != 0 {
		if r, ok := replies[b[1]]; ok {
			return errors.New(r)
		}
		return fmt.Errorf("unknown reply code %d", b[1])
	}
	var n int
	switch b[3] {
	case 1:
		n = 4
	case 4:
		n = 16
	case 3:
		if _, err := io.ReadFull(c, b[:1]); err != nil {
			return fmt.Errorf("read reply: %w", err)
		}
		n = int(b[0])
	default:
		return fmt.Errorf("unknown address type %d in reply", b[3])
	}
	if _, err := io.CopyN(io.Discard, c, int64(n+2)); err != nil { // BND.ADDR, BND.PORT
		return fmt.Errorf("read reply: %w", err)
	}
	return nil
}
