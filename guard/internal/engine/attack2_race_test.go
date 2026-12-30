package engine

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

// Everything here is honestly signed: there is one chain. One execution
// source merely delays the header of the finalized block (by less than the
// hedge) while finality moves on. The late claim then compares the older
// finalized block with the newer anchor and calls that a contradiction.
func TestAttack2SlowHeaderFakesConflict(t *testing.T) {
	x, y := tn.NewTx(payee, 5, 1), tn.NewTx(payee, 6, 2)
	c := tn.New(tn.Options{Slots: 220, Electra: 8, Gloas: 16, Txs: map[uint64][]tn.Tx{150: {x}, 151: {y}}})
	var now atomic.Uint64
	now.Store(200)
	oldFinal := c.Blocks[175].Hash.String() // finality proven in slot 200
	asked, release := make(chan struct{}, 9), make(chan struct{})
	evil := &tn.Server{Chain: c, Hook: func(ctx context.Context, q tn.Call) (any, bool, error) {
		switch {
		case q.Method == "eth_getTransactionReceipt" && q.Params[0] == y.ID.String():
			return nil, true, nil // "do not have it": the honest source is asked at once
		case q.Method == "eth_getBlockByHash" && q.Params[0] == oldFinal:
			asked <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, true, ctx.Err()
			}
		}
		return nil, false, nil
	}}
	good := &tn.Server{Chain: c}
	bn := &tn.Server{Chain: c, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		s := tn.Server{Chain: c, Head: now.Load()}
		v, err := s.Honest(q)
		return v, true, err
	}}
	n, err := beacon.ParseNetwork(tn.NetworkJSON(c.Options))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Config{Network: n, Checkpoint: c.Root(129), Exec: []string{"http://evil", "http://good"}, Beacon: []string{"http://bn"},
		Client: &http.Client{Transport: tn.Hosts{"evil": evil, "good": good, "bn": bn}}, Now: func() time.Time { return tn.TimeOf(now.Load()) }})
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan Result, 1)
	begin := time.Now()
	go func() { first <- e.Check(context.Background(), claimFor(t, x)) }()
	<-asked
	now.Store(210) // the next epoch is finalized
	want(t, e.Check(t.Context(), claimFor(t, y)), Proven)
	close(release)
	want(t, <-first, Proven)
	t.Logf("header delayed for %s", time.Since(begin))
	if s := e.Status(t.Context()); s.Action != Pay {
		t.Errorf("one honest chain, one slow source: status is %s (%s)", s.Action, s.Reason)
	}
	want(t, e.Check(t.Context(), claimFor(t, y)), Proven)
}

// A checkpoint past the weak-subjectivity period must not give a plain "pay".
func TestAttack2PayWithExpiredCheckpoint(t *testing.T) {
	c := tn.New(options(nil))
	js := strings.Replace(string(tn.NetworkJSON(c.Options)), `"seconds_per_slot":12`, `"seconds_per_slot":7200`, 1)
	n, err := beacon.ParseNetwork([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Config{Network: n, Checkpoint: c.Root(8), Exec: []string{"http://a"}, Beacon: []string{"http://a"},
		Client: &http.Client{Transport: tn.Hosts{"a": {Chain: c, Head: head}}}, Now: func() time.Time { return n.SlotTime(head) }})
	if err != nil {
		t.Fatal(err)
	}
	s := e.Status(t.Context())
	if age := e.checkpointAge(); age <= maxCheckpointAge {
		t.Fatal("test is wrong: age", age)
	} else if s.Action == Pay && !strings.Contains(s.Reason, "checkpoint") {
		t.Errorf("the checkpoint is %s old (limit %s), but status says %s: %s", age, maxCheckpointAge, s.Action, s.Reason)
	}
}

// Many providers report a rate limit as an RPC error with HTTP 200.
func TestAttack2RateLimitInBodyIsNotRetried(t *testing.T) {
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{150: {x}}))
	e := guard(t, 129, tn.Hosts{"a": {Chain: c, Head: head}}, []string{"http://a"}, []string{"http://a"})
	next, calls := e.exec[0].hc.Transport, atomic.Int32{}
	e.exec[0].hc = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return reply(r, `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"limit exceeded"}}`), nil
		}
		return next.RoundTrip(r)
	})}
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
}

// ERC-20 tokens that index the amount exist. Their log looks like an NFT's,
// so the guard cannot know, but it says FALSE.
func TestAttack2IndexedAmountIsFalse(t *testing.T) {
	token, one := eth.Address{0x70}, eth.Uint(1)
	var from, to, amount eth.Hash
	from[31], amount[31] = 1, 5
	copy(to[12:], payee[:])
	i := uint64(0)
	c := &Claim{ChainID: 1, Asset: token.String(), To: payee, Amount: "5", LogIndex: &i}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	b := &eth.Block{Header: &eth.Header{}, Txs: []*eth.Tx{{}}, Receipts: []*eth.Receipt{{Status: &one, Logs: []eth.Log{{Address: token, Topics: []eth.Hash{transferTopic, from, to, amount}}}}}}
	if v, reason, _ := judge(c, b, 0); v == False {
		t.Errorf("a transfer of exactly the claimed amount to the payee is FALSE: %s", reason)
	}
}
