package l2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// status is the network's on the recorded state. The recorded deposit's block
// stands for the one that should be accepted by now.
func (w *world) status(t *testing.T, down bool, l1 engine.Action) engine.Status {
	t.Helper()
	srv := w.state.serve(w.quiet())
	l2 := byHash(w.l2())
	n := network(t, w.fixture, hosts{"l1": srv, "b": w.l1(), "l2": l2})
	a3final(n, w, srv)
	c, err := engine.ParseClaim(w.claim(t, "token"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := n.blocks.do(t.Context(), blockKey{n.l2.Sources()[0], n.Check(t.Context(), c).Block.Hash}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if down {
		l2 = roundTrip(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })
	}
	fresh := network(t, w.fixture, hosts{"l1": srv, "b": w.l1(), "l2": l2})
	fresh.final = n.final
	return fresh.status(t.Context(), engine.Status{Action: l1, Reason: "as told"}, func(*eth.Header) *eth.Header { return b.Header })
}

// byHash also serves blocks by hash that were recorded by number.
func byHash(next http.RoundTripper) http.RoundTripper {
	var mu sync.Mutex
	seen := map[string]json.RawMessage{}
	return a3rpc(roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		var one struct{ Result json.RawMessage }
		var block struct{ Hash string }
		if json.Unmarshal(b, &one) == nil && json.Unmarshal(one.Result, &block) == nil && block.Hash != "" {
			mu.Lock()
			seen[block.Hash] = one.Result
			mu.Unlock()
		}
		resp.Body = io.NopCloser(bytes.NewReader(b))
		return resp, nil
	}), 0, func(method string, p []json.RawMessage) any {
		mu.Lock()
		defer mu.Unlock()
		if b := seen[a3str(p[0])]; method == "eth_getBlockByHash" && b != nil && string(p[1]) == "false" {
			return b
		}
		return nil
	})
}

func TestStatus(t *testing.T) {
	for _, chain := range chains {
		real := newWorld(t, chain)
		name := real.name(chain)
		t.Run(name, func(t *testing.T) {
			if st := real.clone().status(t, false, engine.Pay); st.Action != engine.Pay || st.Network != name {
				t.Errorf("all well: %s %s (%s)", st.Network, st.Action, st.Reason)
			}
			for _, a := range []engine.Action{engine.Hold, engine.Stop} {
				if st := real.clone().status(t, false, a); st.Action != a || !strings.Contains(st.Reason, "as told") {
					t.Errorf("Ethereum says %s: %s (%s)", a, st.Action, st.Reason)
				}
			}
			if st := real.clone().status(t, true, engine.Pay); st.Action != engine.Hold {
				t.Errorf("no node: %s (%s)", st.Action, st.Reason)
			}
		})
	}
}

func (fx *fixture) name(chain uint64) string { return specs[chain].name }

// The contracts decide between stop and hold.
func TestStatusOfContracts(t *testing.T) {
	for _, chain := range chains {
		real := newWorld(t, chain)
		n := &Network{spec: specs[chain]}
		run := func(name string, want engine.Action, change func(w *world)) {
			t.Run(n.name+" "+name, func(t *testing.T) {
				w := real.clone()
				change(w)
				srv := w.state.serve(w.quiet())
				m := network(t, w.fixture, hosts{"l1": srv, "b": w.l1(), "l2": w.l2()})
				a3final(m, w, srv)
				if st := m.Status(t.Context(), engine.Status{Action: engine.Pay}); st.Action != want {
					t.Errorf("%s (%s), want %s", st.Action, st.Reason, want)
				}
			})
		}
		first := n.contracts[0]
		run("upgraded", engine.Stop, func(w *world) { w.state.change(first.addr, implSlot, 31, first.impl[19]^1) })
		if n.kind == arbitrum {
			run("paused", engine.Stop, func(w *world) { w.state.set(arbRollup, word(51), word(1)) })
		} else {
			run("paused", engine.Stop, func(w *world) { w.pause(n, 0) })
			run("no games", engine.Hold, func(w *world) { w.state.set(n.factory, word(slotGameList), eth.Hash{}) })
		}
	}
}

func TestLately(t *testing.T) {
	l1 := &eth.Header{Number: 26_000_000, Time: 1_798_000_000}
	if h := (&Network{spec: specs[10]}).lately(l1); uint64(l1.Time-h.Time) != 8*86400 {
		t.Errorf("OP Mainnet looks back %d s", l1.Time-h.Time)
	}
	if h := (&Network{spec: specs[42161]}).lately(l1); number(h.MixHash[8:16]) != 26_000_000-45_818-7200 {
		t.Errorf("Arbitrum looks from block %d", number(h.MixHash[8:16]))
	}
}
