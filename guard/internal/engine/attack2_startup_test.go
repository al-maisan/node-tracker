package engine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

// The same false conflict at start-up, by one liar (execution and beacon)
// next to an honest provider whose beacon answers after 5 s: the liar serves
// a valid but older finality update at once and stalls one header request.
func TestAttack2StartupFalseConflict(t *testing.T) {
	xs := map[uint64][]tn.Tx{}
	for s := uint64(140); s < 150; s++ {
		xs[s] = []tn.Tx{tn.NewTx(payee, int64(s), s)}
	}
	c := tn.New(options(xs))
	synctest.Test(t, func(t *testing.T) {
		evil := func(ctx context.Context, q tn.Call) (any, bool, error) {
			switch {
			case q.Method == "finality_update":
				return map[string]any{"data": c.Update(190, 191, tn.Seats, false)}, true, nil
			case q.Method == "eth_getBlockByHash" && q.Params[1] == false:
				<-ctx.Done()
				return nil, true, ctx.Err()
			case q.Method == "eth_getTransactionReceipt" && q.Params[0] != xs[140][0].ID.String():
				return nil, true, nil
			}
			return nil, false, nil
		}
		slow := func(_ context.Context, q tn.Call) (any, bool, error) {
			if q.Method == "finality_update" {
				time.Sleep(5 * time.Second)
			}
			return nil, false, nil
		}
		e := guard(t, 161, tn.Hosts{"evil": {Chain: c, Head: head, Hook: evil}, "good": {Chain: c, Head: head, Hook: slow}},
			[]string{"http://evil", "http://good"}, []string{"http://evil", "http://good"})
		out := make(chan Result, 10)
		for i := range uint64(10) { // a stream of claims, one a second
			go func() { out <- e.Check(context.Background(), claimFor(t, xs[140+i][0])) }()
			time.Sleep(time.Second)
		}
		for range 10 {
			want(t, <-out, Proven)
		}
		time.Sleep(10 * time.Second)
		if s := e.Status(t.Context()); s.Action != Pay {
			t.Errorf("status is %s (%s)", s.Action, s.Reason)
		}
		want(t, e.Check(t.Context(), claimFor(t, xs[149][0])), Proven)
		time.Sleep(5 * time.Minute)
	})
}
