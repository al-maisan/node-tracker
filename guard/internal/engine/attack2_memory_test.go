package engine

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
	"github.com/al-maisan/node-tracker/internal/httpx"
)

func reply(r *http.Request, s string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(s)), Request: r}
}

func liveHeap() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// decode counts "{" and "null", but encoding/json goes on after an element of
// the wrong type, having already made room for it. "0," is two bytes.
func TestAttack2NumberElementsAmplifyMemory(t *testing.T) {
	const n = 1 << 20
	for name, make := range map[string]func() (any, string, string){
		"transactions": func() (any, string, string) {
			return new(struct {
				Txs []*eth.Tx `json:"transactions"`
			}), `{"transactions":[`, `]}`
		},
		"receipts": func() (any, string, string) { return new([]*eth.Receipt), `[`, `]` },
	} {
		for _, el := range []string{"0", `""`, "[]"} {
			out, pre, post := make()
			b := []byte(pre + strings.Repeat(el+",", n-1) + el + post)
			var a, z runtime.MemStats
			runtime.ReadMemStats(&a)
			err := decode(b, out)
			runtime.ReadMemStats(&z)
			per := float64(z.TotalAlloc-a.TotalAlloc) / float64(len(b))
			runtime.KeepAlive(out)
			t.Logf("%s of %s: %.0f times allocated, err %v", name, el, per, err)
			if per > 40 {
				t.Errorf("%s of %s: %.0f bytes allocated per byte, %.1f GiB for one reply at the limit", name, el, per, per*bodyLimit/(1<<30))
			}
		}
	}
}

// Blocks are cached before they are linked to the finalized chain, up to 128
// of any size: a liar fills the cache with blocks of its own.
func TestAttack2FakeBlocksFillCache(t *testing.T) {
	const claims, size = 24, 1 << 20
	c := tn.New(options(nil))
	fakes := map[string]*tn.Block{}
	byTx := map[string]*tn.Block{}
	var txs []tn.Tx
	for i := range claims {
		x := tn.NewTx(payee, 5, uint64(1000+i))
		b := tn.NewBlock(1<<40, eth.Hash{1}, eth.Hash{}, bytes.Repeat([]byte{byte(i + 1)}, size), []tn.Tx{x})
		fakes[b.Hash.String()], byTx[x.ID.String()] = b, b
		txs = append(txs, x)
	}
	e := guard(t, 129, tn.Hosts{"evil": {Chain: c, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		if len(q.Params) == 0 {
			return nil, false, nil
		}
		k, _ := q.Params[0].(string)
		if b := byTx[k]; b != nil {
			return map[string]any{"blockHash": b.Hash}, true, nil
		}
		if b := fakes[k]; b != nil {
			if q.Method == "eth_getBlockReceipts" {
				return b.Recs, true, nil
			}
			return b.JSON(true), true, nil
		}
		return nil, false, nil
	}}, "good": {Chain: c, Head: head}}, []string{"http://evil", "http://good"}, []string{"http://good"})
	before := liveHeap()
	for _, x := range txs {
		want(t, e.Check(t.Context(), claimFor(t, x)), CannotTell)
	}
	kept := liveHeap() - min(before, liveHeap())
	e.mu.Lock()
	n := len(e.blocks)
	e.mu.Unlock()
	runtime.KeepAlive(e)
	t.Logf("%d fake blocks kept, %d MiB live", n, kept>>20)
	if n > 0 {
		per := float64(kept) / claims / (2 * size) // of its size on the wire
		t.Errorf("%d of %d blocks that no signature covers stay cached; %d at the reply limit hold %.1f GiB", n, claims, blocksKept, per*bodyLimit*blocksKept/(1<<30))
	}
}

// net/http quotes parts of a broken reply in its errors, and so does the
// guard: a proxy that echoes the request path puts the key in the output.
func TestAttack2BrokenReplyLeaksKey(t *testing.T) {
	for name, raw := range map[string]string{
		"status line": "ERR cannot route %s\r\n\r\n",
		"status code": "HTTP/1.1 %s x\r\n\r\n",
		"header":      "HTTP/1.1 200 OK\r\nbad %s\r\n\r\n",
		"redirect":    "HTTP/1.1 302 Found\r\nLocation: http://h:bad%s\r\nContent-Length: 0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					buf := make([]byte, 4096)
					k, _ := c.Read(buf)
					path := strings.Fields(string(buf[:k]) + " - -")[1]
					_, _ = io.WriteString(c, strings.Replace(raw, "%s", path, 1))
					c.Close()
				}
			}()
			s, err := newSource("http://"+l.Addr().String()+"/v2/SECRETKEY", httpx.NewClient())
			if err != nil {
				t.Fatal(err)
			}
			var out any
			err = s.call(t.Context(), &out, "eth_chainId")
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), "SECRETKEY") {
				t.Errorf("leaks the key: %.200s", err)
			}
		})
	}
}
