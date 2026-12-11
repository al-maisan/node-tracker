package socks

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// proxy is a fake SOCKS5 proxy. reply is the REP code it answers CONNECT
// with; on 0 it connects to backend. method is the method it picks.
type proxy struct {
	addr   string
	target chan string // host:port of each CONNECT
}

func newProxy(t *testing.T, method, reply byte, backend string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &proxy{addr: ln.Addr().String(), target: make(chan string, 8)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c, method, reply, backend)
		}
	}()
	return p
}

func (p *proxy) serve(c net.Conn, method, reply byte, backend string) {
	defer c.Close()
	r := bufio.NewReader(c)
	read := func(n int) []byte {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil
		}
		return b
	}
	h := read(2)
	if h == nil || h[0] != 5 || read(int(h[1])) == nil {
		return
	}
	c.Write([]byte{5, method})
	if method != 0 {
		return
	}
	req := read(4)
	if req == nil || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1, 4:
		host = net.IP(read(map[byte]int{1: 4, 4: 16}[req[3]])).String()
	case 3:
		n, _ := r.ReadByte()
		host = string(read(int(n)))
	}
	port := read(2)
	if port == nil {
		return
	}
	p.target <- net.JoinHostPort(host, strconv.Itoa(int(port[0])<<8|int(port[1])))
	if reply != 0 {
		c.Write([]byte{5, reply, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	b, err := net.Dial("tcp", backend)
	if err != nil {
		return
	}
	defer b.Close()
	c.Write([]byte{5, 0, 0, 3, 4, 'h', 'o', 's', 't', 0, 80}) // a domain BND.ADDR
	go io.Copy(b, r)
	io.Copy(c, b)
}

// echo is a TCP server that echoes one line.
func echo(t *testing.T) string {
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
			go func() {
				defer c.Close()
				l, _ := bufio.NewReader(c).ReadString('\n')
				c.Write([]byte(l))
			}()
		}
	}()
	return ln.Addr().String()
}

func TestDial(t *testing.T) {
	p := newProxy(t, 0, 0, echo(t))
	for _, addr := range []string{"abc.onion:50001", "10.1.2.3:50001", "[2001:db8::1]:50001"} {
		c, err := Dial(context.Background(), p.addr, addr)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		if got := <-p.target; got != addr {
			t.Errorf("CONNECT %s, want %s", got, addr)
		}
		c.Write([]byte("ping\n"))
		l, err := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if err != nil || l != "ping\n" {
			t.Errorf("%s: echo %q, %v", addr, l, err)
		}
	}
}

func TestDialErrors(t *testing.T) {
	notSOCKS, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer notSOCKS.Close()
	go func() {
		for {
			c, err := notSOCKS.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			c.Close()
		}
	}()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := closed.Addr().String()
	closed.Close()

	for _, tc := range []struct {
		name, proxy, addr, want string
	}{
		{"host unreachable", newProxy(t, 0, 4, "").addr, "x.onion:1", "host unreachable"},
		{"general failure", newProxy(t, 0, 1, "").addr, "x.onion:1", "general SOCKS server failure"},
		{"unknown reply", newProxy(t, 0, 99, "").addr, "x.onion:1", "unknown reply code 99"},
		{"auth required", newProxy(t, 0xff, 0, "").addr, "x.onion:1", "requires authentication"},
		{"not socks", notSOCKS.Addr().String(), "x.onion:1", "not a SOCKS5 proxy"},
		{"bad port", newProxy(t, 0, 0, "").addr, "x.onion:http", "invalid port"},
		{"port 0", newProxy(t, 0, 0, "").addr, "x.onion:0", "invalid port"},
		{"long host", newProxy(t, 0, 0, "").addr, strings.Repeat("a", 256) + ":1", "invalid host name length"},
	} {
		_, err := Dial(context.Background(), tc.proxy, tc.addr)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "socks connect tcp "+tc.proxy+"->") {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if _, err := Dial(context.Background(), closedAddr, "x.onion:1"); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("proxy down: err = %v, want connection refused", err)
	}
}

// A proxy that never answers is given up on when ctx ends, at its
// deadline or when it is cancelled.
func TestDialContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // silent until the test ends
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Dial(ctx, ln.Addr().String(), "x.onion:1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("deadline: err = %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := Dial(ctx, ln.Addr().String(), "x.onion:1"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}
