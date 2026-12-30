package engine

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

var payee = eth.Address{0xaa}

const head = 200 // finalizes slot 176, whose bid proves execution block 175

type hook = func(context.Context, tn.Call) (any, bool, error)

func options(txs map[uint64][]tn.Tx) tn.Options {
	return tn.Options{Slots: head, Electra: 8, Gloas: 16, Txs: txs}
}

// guard has an execution and a beacon URL for each host, in order.
func guard(t testing.TB, checkpoint uint64, hosts tn.Hosts, exec, beacons []string) *Engine {
	t.Helper()
	var first *tn.Server
	for _, h := range hosts {
		first = h
	}
	n, err := beacon.ParseNetwork(tn.NetworkJSON(first.Options))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	e, err := New(Config{Network: n, Checkpoint: first.Root(checkpoint), Exec: exec, Beacon: beacons, Client: &http.Client{Transport: hosts},
		Now: func() time.Time { return tn.TimeOf(head).Add(time.Since(start)) }})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func claimFor(t testing.TB, x tn.Tx) *Claim {
	t.Helper()
	c, err := ParseClaim(fmt.Appendf(nil, `{"id":"x","chain_id":%d,"asset":"ETH","tx_hash":"%s","to":"%s","amount":"%d"}`, tn.ChainID, x.ID, x.To, x.Value))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func want(t *testing.T, r Result, v Verdict) {
	t.Helper()
	if r.Verdict != v {
		t.Errorf("got %s (%.300s), want %s", r.Verdict, r.Reason, v)
	}
}

// Real payments at every distance, in all formats, are proven.
func TestHeldHonestPayments(t *testing.T) {
	txs := map[uint64][]tn.Tx{}
	for s := uint64(1); s <= head; s++ {
		txs[s] = []tn.Tx{tn.NewTx(payee, int64(s), s)}
	}
	for _, full := range []bool{false, true} {
		o := options(txs)
		o.FullHeader = full
		c := tn.New(o)
		for _, cp := range []uint64{8, 63, 64, 128, 170} {
			e := guard(t, cp, tn.Hosts{"a": {Chain: c, Head: head}}, []string{"http://a"}, []string{"http://a"})
			for s := uint64(head); s > 0; s-- {
				v := Proven
				if s > 175 {
					v = NotYet
				}
				want(t, e.Check(t.Context(), claimFor(t, txs[s][0])), v)
				if t.Failed() {
					t.Fatalf("slot %d, checkpoint %d", s, cp)
				}
			}
		}
	}
}

// EIP-2935: block a proves a-8191 .. a-1; ring slot n%8191 holds n until
// block n+8192. The window's edge, two hops and the activation period.
func TestHeldHistoryWindowEdges(t *testing.T) {
	const top = 8400
	txs := map[uint64][]tn.Tx{}
	for _, s := range []uint64{1, 100, 167, 168, 169, 8000, 8300} {
		txs[s] = []tn.Tx{tn.NewTx(payee, int64(s), s)}
	}
	hist := map[uint64]uint64{8359: 168} // lowest anchor, 8359-8191; block 168 has no proof itself: before activation
	c := tn.New(tn.Options{Slots: top, Electra: 8, Gloas: 16, Txs: txs, History: hist})
	var walks atomic.Int64
	s := &tn.Server{Chain: c, Head: top, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		if q.Method == "eth_getBlockByNumber" {
			walks.Add(1)
		}
		return nil, false, nil
	}}
	n, err := beacon.ParseNetwork(tn.NetworkJSON(c.Options))
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []uint64{168, 167, 1, 100, 169, 8000, 8300} {
		e, err := New(Config{Network: n, Checkpoint: c.Root(top - 24), Exec: []string{"http://a"}, Beacon: []string{"http://a"},
			Client: &http.Client{Transport: tn.Hosts{"a": s}}, Now: func() time.Time { return tn.TimeOf(top) }})
		if err != nil {
			t.Fatal(err)
		}
		walks.Store(0)
		want(t, e.Check(t.Context(), claimFor(t, txs[at][0])), Proven)
		if at == 168 && walks.Load() > shortWalk { // a few headers link the two finalized blocks
			t.Error("the proof at the window's edge was not used")
		}
	}
}

// The first source wraps the real transaction in a block of its own, far
// above finality. The block is self-consistent, so it is cached, and from
// then on every honest source is asked about the liar's block.
func TestAttackFakeBlockPoisonsLocate(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	fake := tn.NewBlock(1<<40, eth.Hash{1}, eth.Hash{}, nil, []tn.Tx{x})
	lies := func(_ context.Context, q tn.Call) (any, bool, error) {
		switch q.Method {
		case "eth_getTransactionReceipt":
			return map[string]any{"blockHash": fake.Hash}, true, nil
		case "eth_getBlockByHash":
			if q.Params[0] == fake.Hash.String() {
				return fake.JSON(true), true, nil
			}
		case "eth_getBlockReceipts":
			return fake.Recs, true, nil
		}
		return nil, false, nil
	}
	e := guard(t, 129, tn.Hosts{"evil": {Chain: c, Head: head, Hook: lies}, "good": {Chain: c, Head: head}},
		[]string{"http://evil", "http://good"}, []string{"http://good"})
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
}

// One honest source, an ordinary reorg: the transaction moves to another
// block between two checks.
func TestAttackReorgLeavesStaleIndex(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	o := options(map[uint64][]tn.Tx{190: {x}})
	o.ForkAt, o.Salt = 189, 1
	before := tn.New(o)
	o = options(map[uint64][]tn.Tx{191: {x}})
	o.Slots = 260
	after := tn.New(o)
	srv := &tn.Server{Chain: before, Head: head}
	n, _ := beacon.ParseNetwork(tn.NetworkJSON(o))
	now := uint64(head)
	e, err := New(Config{Network: n, Checkpoint: after.Root(170), Exec: []string{"http://a"}, Beacon: []string{"http://a"},
		Client: &http.Client{Transport: tn.Hosts{"a": srv}}, Now: func() time.Time { return tn.TimeOf(now) }})
	if err != nil {
		t.Fatal(err)
	}
	want(t, e.Check(t.Context(), claimFor(t, x)), NotYet)
	srv.Chain, srv.Head, now = after, 250, 250
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
}

// A liar that names the right block but stalls its content makes the honest
// hedge wait for the same fetch and then inherit the liar's error.
func TestAttackStalledBlockFetchIsShared(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	asked := make(chan struct{}, 9)
	e := guard(t, 129, tn.Hosts{
		"evil": {Chain: c, Head: head, Hook: func(ctx context.Context, q tn.Call) (any, bool, error) {
			if q.Method == "eth_getBlockByHash" && q.Params[1] == true {
				select { // answer garbage once the honest source is in
				case <-asked:
					time.Sleep(300 * time.Millisecond)
				case <-ctx.Done():
				}
				return "garbage", true, ctx.Err()
			}
			return nil, false, nil
		}},
		"good": {Chain: c, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
			if q.Method == "eth_getTransactionReceipt" {
				asked <- struct{}{}
			}
			return nil, false, nil
		}},
	}, []string{"http://evil", "http://good"}, []string{"http://good"})
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
}

// A caller that gives up must not fail another caller's claim.
func TestAttackCancelledCallerFailsOthers(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	var fetches atomic.Int32
	started := make(chan struct{})
	e := guard(t, 129, tn.Hosts{"good": {Chain: c, Head: head, Hook: func(ctx context.Context, q tn.Call) (any, bool, error) {
		if q.Method == "eth_getBlockByHash" && q.Params[1] == true && fetches.Add(1) == 1 {
			close(started)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		}
		return nil, false, ctx.Err()
	}}}, []string{"http://good"}, []string{"http://good"})
	ctx, cancel := context.WithCancel(t.Context())
	go e.Check(ctx, claimFor(t, x))
	<-started
	time.AfterFunc(300*time.Millisecond, cancel)
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
}

// A liar that stalls the parent walk holds the walk lock, so the honest hedge
// cannot even start.
func TestAttackStalledWalkHoldsLock(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{140: {x}}))
	e := guard(t, 129, tn.Hosts{
		"evil": {Chain: c, Head: head, Hook: func(ctx context.Context, q tn.Call) (any, bool, error) {
			if q.Method == "eth_getBlockByNumber" {
				<-ctx.Done()
				return nil, true, ctx.Err()
			}
			return nil, false, nil
		}},
		"good": {Chain: c, Head: head},
	}, []string{"http://evil", "http://good"}, []string{"http://good"})
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	want(t, e.Check(ctx, claimFor(t, x)), Proven) // the hedge starts after 4 s and needs milliseconds
}

// A beacon source that answers 503 just before the call timeout uses up the
// whole time of a claim before the honest one is asked.
func TestAttackSlowBeaconStarvesHonest(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	slow := func(ctx context.Context, q tn.Call) (any, bool, error) {
		select {
		case <-time.After(14 * time.Second):
			return nil, true, tn.ErrStatus(503)
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}
	for name, f := range map[string]func(*testing.T, *Engine){
		"claim": func(t *testing.T, e *Engine) { want(t, e.Check(t.Context(), claimFor(t, x)), Proven) },
		"status": func(t *testing.T, e *Engine) {
			if s := e.Status(t.Context()); s.Action != Pay {
				t.Errorf("status is %s (%.300s), want pay", s.Action, s.Reason)
			}
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			f(t, guard(t, 129, tn.Hosts{"evil": {Chain: c, Head: head, Hook: slow}, "good": {Chain: c, Head: head}},
				[]string{"http://good"}, []string{"http://evil", "http://good"}))
			t.Logf("%s took %s", name, time.Since(start))
			time.Sleep(2 * time.Minute) // fake time: lets the slow source's requests end
		})
	}
}

// A claim waits for another claim's finality refresh even when its own time is
// up: the lock does not look at the context.
func TestAttackDeadlineIgnoredWhileSyncing(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	started := make(chan struct{}, 9)
	e := guard(t, 129, tn.Hosts{"a": {Chain: c, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		if q.Method == "bootstrap" {
			started <- struct{}{}
			time.Sleep(2 * time.Second)
		}
		return nil, false, nil
	}}}, []string{"http://a"}, []string{"http://a"})
	go e.Check(context.Background(), claimFor(t, x))
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	e.Check(ctx, claimFor(t, x))
	if d := time.Since(start); d > time.Second {
		t.Errorf("a claim with 200ms left returned after %s", d)
	}
}

// The updates reply is not cut to the number asked for: a liar repeats one
// valid update and each copy costs two pairings and 512 subgroup checks,
// under the lock that every claim needs.
func TestAttackRepeatedUpdatesBurnTime(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	u := map[string]any{"data": c.Update(3*32+24, 3*32+25, tn.Seats, true)}
	many := make([]any, 100) // 64 MiB hold about 1200
	for i := range many {
		many[i] = u
	}
	measure := func(h hook) time.Duration {
		e := guard(t, 100, tn.Hosts{"evil": {Chain: c, Head: head, Hook: h}, "good": {Chain: c, Head: head}},
			[]string{"http://good"}, []string{"http://evil", "http://good"})
		start := time.Now()
		want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
		return time.Since(start)
	}
	base := measure(nil)
	got := measure(func(_ context.Context, q tn.Call) (any, bool, error) { return many, q.Method == "updates", nil })
	if got > 2*time.Second && got > 10*base {
		t.Errorf("100 copies of one update cost %s instead of %s", got, base)
	}
}

// Replies are decoded in full before anything is checked. "{}," is 3 bytes on
// the wire (far less with gzip) but a whole struct in memory.
func TestAttackMemoryAmplification(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	const n = 1 << 20 // a 3 MiB reply; the limit is 64 MiB
	junk := append(append([]byte(`{"id":1,"result":{"transactions":[`), bytes.Repeat([]byte("{},"), n-1)...), "{}]}}"...)
	e := guard(t, 129, tn.Hosts{"good": {Chain: c, Head: head}}, []string{"http://good"}, []string{"http://good"})
	next := e.exec[0].hc.Transport
	e.exec[0].hc = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		var b bytes.Buffer
		if r.Body != nil {
			if _, err := b.ReadFrom(r.Body); err != nil {
				return nil, err
			}
		}
		if strings.Contains(b.String(), `"eth_getBlockByHash"`) && strings.Contains(b.String(), "true") {
			return &http.Response{StatusCode: 200, Body: readCloser{bytes.NewReader(junk)}, Request: r}, nil
		}
		r = r.Clone(r.Context())
		r.Body = readCloser{bytes.NewReader(b.Bytes())}
		return next.RoundTrip(r)
	})}
	if r := e.Check(t.Context(), claimFor(t, tn.NewTx(payee, 6, 2))); r.Verdict != CannotTell { // warm up
		t.Fatal(r)
	}
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	want(t, e.Check(t.Context(), claimFor(t, x)), CannotTell)
	runtime.ReadMemStats(&b)
	if got := b.TotalAlloc - a.TotalAlloc; got > 30*uint64(len(junk)) {
		t.Errorf("a %d MiB reply made the guard allocate %d MiB: a 64 MiB one takes %d GiB", len(junk)>>20, got>>20, got/uint64(len(junk))*64>>10)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// Decimal parse errors quote the reply, so a source (or a proxy that echoes
// the request path) can put a key or megabytes of text in Reason and logs.
func TestAttackReplyTextInReason(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	e := guard(t, 129, tn.Hosts{"p": {Chain: c, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		return map[string]any{"data": map[string]any{"signature_slot": q.Path + strings.Repeat("A", 1<<20)}}, q.Method == "finality_update" || q.Method == "bootstrap", nil
	}}}, []string{"http://p/v2/SECRETKEY"}, []string{"http://p/v2/SECRETKEY"})
	e2 := e.beacons[0]
	_, err := e2.finality(t.Context())
	if err == nil {
		t.Fatal("garbage accepted")
	}
	if strings.Contains(err.Error(), "SECRETKEY") || len(err.Error()) > 4096 {
		t.Errorf("the error is %d bytes of reply text and holds the key: %.120s", len(err.Error()), err)
	}
}

// both serves forged data first and the honest chain for the rest, as a liar
// with a full node would.
func both(evil, good *tn.Chain, forged any) *tn.Server {
	e, g := &tn.Server{Chain: evil, Head: head}, &tn.Server{Chain: good, Head: head}
	return &tn.Server{Chain: evil, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		if q.Method == "finality_update" {
			return forged, true, nil
		}
		if v, err := e.Honest(q); err == nil && v != nil && q.Method != "updates" {
			return v, true, nil
		}
		v, err := g.Honest(q)
		return v, true, err
	}}
}

// Two finality claims of one committee that contradict each other, but in
// different slots, do not stop the chain.
func TestAttackContradictionInOtherSlotIsMissed(t *testing.T) {
	x, y := tn.NewTx(payee, 5, 1), tn.NewTx(payee, 6, 2)
	good := tn.New(options(map[uint64][]tn.Tx{156: {x}}))
	o := options(map[uint64][]tn.Tx{156: {y}})
	o.ForkAt, o.Salt = 153, 1
	evil := tn.New(o)
	forged := map[string]any{"data": evil.Update(183, 184, 342, false)} // finalizes 160; honest is 168. Period 5 signs both
	for _, order := range [][]string{{"http://good", "http://evil"}, {"http://evil", "http://good"}} {
		e := guard(t, 129, tn.Hosts{"evil": both(evil, good, forged), "good": {Chain: good, Head: 190}}, []string{"http://good", "http://evil"}, order)
		b, a := e.Check(t.Context(), claimFor(t, y)), e.Check(t.Context(), claimFor(t, x))
		if a.Verdict == Proven && b.Verdict == Proven {
			t.Error("both sides of a fork are PROVEN by one guard")
		}
		if s := e.Status(t.Context()); s.Action != Stop {
			t.Errorf("valid signatures contradict each other, but status is %s (%s); honest payment %s, forged payment %s", s.Action, s.Reason, a.Verdict, b.Verdict)
		}
	}
}

// End to end: the committee of a long past period forges a payment.
func TestAttackOldCommitteeForgesPayment(t *testing.T) {
	y := tn.NewTx(payee, 6, 2)
	good := tn.New(options(nil))
	o := options(map[uint64][]tn.Tx{44: {y}})
	o.ForkAt, o.Salt = 41, 1
	evil := tn.New(o)
	e := guard(t, 8, tn.Hosts{"evil": both(evil, good, map[string]any{"data": evil.Update(64, 65, 342, false)}), "good": {Chain: good, Head: head}},
		[]string{"http://good", "http://evil"}, []string{"http://good", "http://evil"})
	if r := e.Check(t.Context(), claimFor(t, y)); r.Verdict == Proven {
		t.Errorf("forged payment is PROVEN by the committee of period 2, but honest finality is in period 5. Trust: %s", r.Trust)
	}
}

// Two sources at one origin (two keys of one provider) share one problem
// entry: the good one erases the report about the bad one.
func TestAttackProblemHiddenBySameOrigin(t *testing.T) {
	c := tn.New(options(nil))
	e := guard(t, 129, tn.Hosts{"p": {Chain: c, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		return "lie", strings.HasPrefix(q.Path, "/bad/") && q.Method == "finality_update", nil
	}}}, []string{"http://p/rpc"}, []string{"http://p/bad", "http://p/good"})
	if s := e.Status(t.Context()); len(s.Problems) == 0 {
		t.Error("the bad source is not reported")
	}
}

// A lone lying beacon source cannot stop the chain or fake freshness.
func TestHeldLiarCannotStop(t *testing.T) {
	c := tn.New(options(nil))
	o := options(nil)
	o.ForkAt, o.Salt = 130, 1
	evil := tn.New(o)
	for name, u := range map[string]map[string]any{
		"too few seats": evil.Update(199, 200, 341, true), "stale": c.Update(170, 171, 512, true),
		"wrong keys": func() map[string]any {
			u := evil.Update(199, 200, 0, true)
			u["sync_aggregate"] = tn.NewCommittee(77).Sign(tn.SigningRoot(o, evil.Root(199), 200), 512)
			return u
		}(),
	} {
		h := tn.Hosts{"evil": {Chain: c, Head: head, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
			return map[string]any{"data": u}, q.Method == "finality_update", nil
		}}, "good": {Chain: c, Head: head}}
		n, _ := beacon.ParseNetwork(tn.NetworkJSON(o))
		e, err := New(Config{Network: n, Checkpoint: c.Root(129), Exec: []string{"http://good"}, Beacon: []string{"http://evil", "http://good"},
			Client: &http.Client{Transport: h}, Now: func() time.Time { return tn.TimeOf(head) }})
		if err != nil {
			t.Fatal(err)
		}
		if s := e.Status(t.Context()); s.Action != Pay || s.Finality.Slot != 176 {
			t.Errorf("%s: %s (%s)", name, s.Action, s.Reason)
		}
	}
}
