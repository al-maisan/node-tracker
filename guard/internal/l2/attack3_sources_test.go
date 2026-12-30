package l2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

// a3net is a network with several Ethereum and layer-2 endpoints.
func a3net(t testing.TB, fx *fixture, rt hosts, l1, l2 []string) *Network {
	t.Helper()
	hc, now := &http.Client{Transport: rt}, func() time.Time { return fx.Now }
	c := engine.Config{Network: beacon.Mainnet(), Exec: l1, Beacon: []string{"http://b"}, Client: hc, Now: now}
	if err := c.Checkpoint.UnmarshalText([]byte(fx.Checkpoint)); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(c)
	if err != nil {
		t.Fatal(err)
	}
	n, err := New(e, fx.chain, l2, hc, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// a3final makes the network see the world's state as finalized.
func a3final(n *Network, w *world, srv *stateServer) {
	h := *w.header
	h.StateRoot = srv.accounts.root
	n.final = func(context.Context) (*eth.Header, beacon.Finality, error) {
		return &h, beacon.Finality{ExecHash: h.ComputeHash()}, nil
	}
}

// a3rpc lets f answer a call, after a delay; what it does not know goes on.
func a3rpc(next http.RoundTripper, delay time.Duration, f func(method string, p []json.RawMessage) any) http.RoundTripper {
	return roundTrip(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		var q struct {
			Method string
			Params []json.RawMessage
		}
		if json.Unmarshal(b, &q) == nil && f != nil {
			if v := f(q.Method, q.Params); v != nil {
				out, err := json.Marshal(map[string]any{"id": 1, "result": v})
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(out)), Request: r}, err
			}
		}
		if next == nil {
			return nil, errors.New("connection refused")
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		return next.RoundTrip(r)
	})
}

func a3str(p json.RawMessage) (s string) { _ = json.Unmarshal(p, &s); return s }

// a3block is a self-consistent block that says it saw Ethereum block l1.
func a3block(t testing.TB, num uint64, state eth.Hash, extra []byte, l1 uint64, txs ...tn.Tx) *tn.Block {
	b := tn.NewBlock(num, eth.Hash{1}, state, extra, txs)
	var mix eth.Hash
	copy(mix[8:16], u64(l1))
	b.Header["mixHash"] = mix
	j, err := json.Marshal(b.Header)
	if err != nil {
		t.Fatal(err)
	}
	h := new(eth.Header)
	if err := json.Unmarshal(j, h); err != nil {
		t.Fatal(err)
	}
	b.Hash = h.ComputeHash()
	b.Header["hash"] = b.Hash
	return b
}

func a3json(b *tn.Block) map[string]any {
	m := map[string]any{"transactions": b.Txs}
	for k, v := range b.Header {
		m[k] = v
	}
	return m
}

func a3claim(t testing.TB, chain uint64, x tn.Tx) *engine.Claim {
	c, err := engine.ParseClaim(fmt.Appendf(nil, `{"chain_id":%d,"asset":"ETH","tx_hash":"%s","to":"%s","amount":"%d"}`, chain, x.ID, x.To, x.Value))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// One lying Ethereum endpoint answers every eth_getLogs with one genuine, but
// old, confirmation. The honest endpoint is then never asked for the logs.
func TestAttack3OldConfirmationHidesTheRightOne(t *testing.T) {
	w := newWorld(t, 42161).clone()
	old := a3block(t, 1000, eth.Hash{}, nil, 1)
	send := eth.Hash{0xaa}
	w.state.set(arbOutbox, inMap(send, slotRoots), old.Hash) // the outbox keeps all roots for ever
	srv := w.state.serve(w.quiet())
	liar := a3rpc(srv, 0, func(m string, _ []json.RawMessage) any {
		if m == "eth_getLogs" {
			return []any{map[string]any{"topics": []eth.Hash{sendRootUpdated, send, old.Hash}}}
		}
		return nil
	})
	l2 := a3rpc(w.l2(), 0, func(m string, p []json.RawMessage) any {
		if m == "eth_getBlockByHash" && a3str(p[0]) == old.Hash.String() {
			return a3json(old)
		}
		return nil
	})
	rt := hosts{"evil": liar, "good": srv, "b": w.l1(), "l2": l2}
	for _, c := range []struct {
		name string
		l1   []string
	}{{"honest alone", []string{"http://good"}}, {"liar and honest", []string{"http://evil", "http://good"}}} {
		n := a3net(t, w.fixture, rt, c.l1, []string{"http://l2"})
		a3final(n, w, srv)
		if r := check(t, n, w.claim(t, "token")); r.Verdict != engine.Proven {
			t.Errorf("%s: %s (%s), want PROVEN", c.name, r.Verdict, r.Reason)
		}
	}
}

// Blocks that a node made up stay in the cache.
func TestAttack3FakeBlocksFillCache(t *testing.T) {
	const claims, size = 24, 1 << 20
	w := newWorld(t, 42161)
	srv := w.state.serve(w.quiet())
	blocks := map[string]*tn.Block{}
	var txs []tn.Tx
	for i := range claims {
		x := tn.NewTx(eth.Address{19: 7}, 5, uint64(i))
		b := a3block(t, 1000, eth.Hash{}, bytes.Repeat([]byte{byte(i + 1)}, size), 1<<40, x)
		blocks[x.ID.String()], blocks[b.Hash.String()] = b, b
		txs = append(txs, x)
	}
	l2 := a3rpc(nil, 0, func(m string, p []json.RawMessage) any {
		b := blocks[a3str(p[0])]
		switch {
		case b == nil:
			return nil
		case m == "eth_getTransactionReceipt":
			return map[string]any{"blockHash": b.Hash}
		case m == "eth_getBlockReceipts":
			return b.Recs
		}
		return a3json(b)
	})
	n := a3net(t, w.fixture, hosts{"good": srv, "b": w.l1(), "l2": l2}, []string{"http://good"}, []string{"http://l2"})
	a3final(n, w, srv)
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	for _, x := range txs {
		if r := n.Check(t.Context(), a3claim(t, 42161, x)); r.Verdict == engine.Proven || r.Verdict == engine.False {
			t.Fatalf("%s (%s)", r.Verdict, r.Reason)
		}
	}
	kept := heap() - min(before, heap())
	n.blocks.mu.Lock()
	have := len(n.blocks.order)
	n.blocks.mu.Unlock()
	runtime.KeepAlive(n)
	if have > 0 && kept > claims*size/2 {
		t.Errorf("%d made-up blocks stay cached, %d MiB live; %d at the 64 MiB reply limit hold %.1f GiB", have, kept>>20, blocksKept, float64(kept)/claims/(2*size)*(64<<20)*blocksKept/(1<<30))
	}
}

// A liar invents a block far below the accepted one. Linking it holds
// root.walk, for which the honest node's claim under the same root waits.
func TestAttack3InventedOldBlockHoldsTheWalk(t *testing.T) {
	const hops = 20
	ring := specs[42161].ring
	top := 21 * ring
	w := newWorld(t, 42161).clone()
	seen := uint64(w.header.Number) - 45_818 - 2000 // Ethereum block that the deposit's block saw
	pay := tn.NewTx(eth.Address{19: 7}, 5, 1)
	blocks, states := map[string]*tn.Block{}, map[string]*stateServer{}
	var next *tn.Block
	for k := uint64(hops); ; k-- { // oldest first; the state of each proves the one a ring below
		num, root := top-k*ring, eth.Hash{}
		if next != nil {
			s := testState{}
			s.set(historyContract, word((num-ring)%ring), next.Hash)
			// every ring step has the same slot, so one value is enough
			srv := s.serve(nil)
			states[quantity(num)], root = srv, srv.accounts.root
		}
		var txs []tn.Tx
		if k == 0 {
			txs = []tn.Tx{pay}
		}
		next = a3block(t, num, root, nil, seen, txs...)
		blocks[next.Hash.String()] = next
		if k == 0 {
			break
		}
	}
	deposit := next
	forged := a3block(t, top-hops*ring+1, eth.Hash{}, []byte("x"), seen, pay)
	send := eth.Hash{0xbb}
	w.state.set(arbOutbox, inMap(send, slotRoots), deposit.Hash)
	srv := w.state.serve(w.quiet())
	l1 := a3rpc(srv, 0, func(m string, _ []json.RawMessage) any {
		if m == "eth_getLogs" {
			return []any{map[string]any{"topics": []eth.Hash{sendRootUpdated, send, deposit.Hash}}}
		}
		return nil
	})
	node := func(delay time.Duration, shown *tn.Block) http.RoundTripper {
		return a3rpc(roundTrip(func(r *http.Request) (*http.Response, error) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			time.Sleep(delay) // state proofs only
			for num, s := range states {
				if bytes.Contains(b, []byte(`"eth_getProof"`)) && bytes.Contains(b, []byte(`"`+num+`"`)) {
					r.Body = io.NopCloser(bytes.NewReader(b))
					return s.RoundTrip(r)
				}
			}
			return nil, errors.New("connection refused")
		}), 0, func(m string, p []json.RawMessage) any {
			if m == "eth_getTransactionReceipt" {
				return map[string]any{"blockHash": shown.Hash}
			}
			b := blocks[a3str(p[0])]
			if shown == forged && b == nil && a3str(p[0]) == forged.Hash.String() {
				b = forged
			}
			switch {
			case b == nil:
				return nil
			case m == "eth_getBlockReceipts":
				return b.Recs
			case m == "eth_getBlockByHash":
				if b != deposit && b != forged {
					time.Sleep(delay)
				}
				return a3json(b)
			}
			return nil
		})
	}
	const slow = 3500 * time.Millisecond // less than the head start of 4 s
	for _, c := range []struct {
		name  string
		first http.RoundTripper
	}{{"slow but honest, and honest", node(slow, deposit)}, {"fast liar and honest", node(0, forged)}, {"slow liar and honest", node(slow, forged)}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				n := a3net(t, w.fixture, hosts{"l1": l1, "first": c.first, "good": node(0, deposit)}, []string{"http://l1"}, []string{"http://first", "http://good"})
				a3final(n, w, srv)
				r := n.Check(t.Context(), a3claim(t, 42161, pay))
				if r.Verdict != engine.Proven {
					t.Errorf("after %s: %s (%s), want PROVEN", time.Since(start), r.Verdict, r.Reason)
				}
				t.Logf("%s after %s", r.Verdict, time.Since(start))
				time.Sleep(time.Minute) // calls that nobody waits for end here
			})
		})
	}
}

// Endpoints that give true evidence just before the next one would be asked
// remain the preferred ones, and every step then costs that time.
func TestAttack3SlowButTrueEvidence(t *testing.T) {
	for _, chain := range chains {
		fx := load(t, chain)
		t.Run(fmt.Sprint(chain), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const slow = 3900 * time.Millisecond
				rt := hosts{"b": fx.l1(), "good1": fx.l1(), "good2": fx.l2(), "slow1": a3rpc(fx.l1(), slow, nil), "slow2": a3rpc(fx.l2(), slow, nil)}
				n := a3net(t, fx, rt, []string{"http://slow1", "http://good1"}, []string{"http://slow2", "http://good2"})
				start := time.Now()
				r := check(t, n, fx.claim(t, "token"))
				t.Logf("%s after %s (%s)", r.Verdict, time.Since(start), r.Reason)
				if r.Verdict != engine.Proven {
					t.Errorf("%s (%s), want PROVEN", r.Verdict, r.Reason)
				}
				time.Sleep(time.Minute)
			})
		})
	}
}

// A failed Arbitrum submission is not rolled back: the excess of the
// submission fee has already gone from the sender to the fee refund address
// (nitro, arbos/tx_processor.go, StartTxHook: endTxNow with an error).
func TestAttack3FailedRetryableRefundIsNotFalse(t *testing.T) {
	from, refund, other := eth.Address{19: 1}, eth.Address{19: 2}, eth.Address{19: 3}
	n := &Network{spec: specs[42161]}
	for name, typ := range map[string]eth.Uint{"submission": arbSubmit} {
		x := &tx{From: &from, RefundTo: &refund, Beneficiary: &other, DepositValue: new(eth.Big), RetryValue: new(eth.Big), MaxSubmission: new(eth.Big)}
		x.Type, x.Opaque, x.To = typ, true, &other
		x.DepositValue.SetInt64(100) // less than the call value, more than the fee
		x.MaxSubmission.SetInt64(10)
		x.RetryValue.SetInt64(1000)
		b := &block{Block: eth.Block{Header: &eth.Header{}, Txs: []*eth.Tx{&x.Tx}, Receipts: []*eth.Receipt{{Type: typ, Status: new(eth.Uint)}}}, txs: []*tx{x}}
		c, err := engine.ParseClaim(fmt.Appendf(nil, `{"chain_id":42161,"asset":"ETH","tx_hash":"0x%064x","to":"%s","from":"%s","amount":"7"}`, 0, refund, from))
		if err != nil {
			t.Fatal(err)
		}
		if v, why, _ := n.judge(c, b, 0); v != engine.CannotTell {
			t.Errorf("%s: %s (%s), want CANNOT_TELL", name, v, why)
		}
	}
}

// A super root may name the chain only in canonical form.
func TestAttack3SuperRootForms(t *testing.T) {
	pair := func(id eth.Hash, out byte) []byte { return slices.Concat(id[:], bytes.Repeat([]byte{out}, 32)) }
	high := word(10)
	high[0] = 1
	head := append([]byte{1}, u64(5)...)
	for name, c := range map[string]struct {
		p  []byte
		ok bool
	}{
		"plain":          {slices.Concat(head, pair(word(10), 1), pair(word(130), 2)), true},
		"high bits":      {slices.Concat(head, pair(high, 1), pair(word(130), 2)), false},
		"twice":          {slices.Concat(head, pair(word(10), 1), pair(word(10), 1)), false},
		"trailing bytes": {slices.Concat(head, pair(word(10), 1), []byte{0}), false},
		"unaligned":      {slices.Concat(head, []byte{0}, pair(word(10), 1), make([]byte, 63)), false},
	} {
		_, out, err := superOutput(c.p, eth.Keccak(c.p), 10)
		if (err == nil) != c.ok || c.ok && out[0] != 1 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, out, err := superOutput(slices.Concat(head, pair(word(10), 1), pair(word(130), 2)), eth.Keccak(slices.Concat(head, pair(word(10), 1), pair(word(130), 2))), 130); err != nil || out[0] != 2 {
		t.Errorf("Unichain gets %s, %v", out, err)
	}
}
