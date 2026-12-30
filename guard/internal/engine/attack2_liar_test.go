package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

// A liar with random behaviour, first in both lists, next to an honest
// source: true payments stay PROVEN, forged ones never are, and nothing
// stops the chain. Time is fake, so stalls cost nothing.
func TestHeld2RandomLiar(t *testing.T) {
	x30, x100, x150, y := tn.NewTx(payee, 1, 1), tn.NewTx(payee, 2, 2), tn.NewTx(payee, 3, 3), tn.NewTx(payee, 4, 4)
	o := options(map[uint64][]tn.Tx{30: {x30}, 100: {x100}, 150: {x150}})
	o.History = map[uint64]uint64{175: 30}
	good := tn.New(o)
	f := options(map[uint64][]tn.Tx{100: {y}, 150: {y}})
	f.ForkAt, f.Salt = 90, 1
	fork := tn.New(f)
	for seed := range uint64(60) {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			rnd := rand.New(rand.NewPCG(seed, 1))
			roll := func(n int) int { mu.Lock(); defer mu.Unlock(); return rnd.IntN(n) }
			stale := uint64(140 + roll(55))
			lie := func(ctx context.Context, q tn.Call) (any, bool, error) {
				switch roll(9) {
				case 0:
					return nil, true, nil
				case 1:
					return "garbage", true, nil
				case 2, 3:
					if !strings.HasPrefix(q.Method, "eth_") {
						return nil, false, nil // the fork's own updates are validly signed: a real conflict
					}
					v, err := (&tn.Server{Chain: fork, Head: head}).Honest(q)
					return v, true, err
				case 4:
					select {
					case <-time.After(time.Duration(roll(20)) * time.Second):
					case <-ctx.Done():
						return nil, true, ctx.Err()
					}
				case 5:
					return nil, true, tn.ErrStatus([]int{400, 429, 500, 503}[roll(4)])
				case 6:
					if q.Method == "finality_update" {
						return map[string]any{"data": good.Update(stale, stale+1, 400, false)}, true, nil
					}
				case 7:
					if q.Method == "finality_update" {
						return map[string]any{"data": fork.Update(199, 200, 341, true)}, true, nil
					}
				}
				return nil, false, nil
			}
			e := guard(t, 129, tn.Hosts{"evil": {Chain: good, Head: head, Hook: lie}, "good": {Chain: good, Head: head}},
				[]string{"http://evil", "http://good"}, []string{"http://evil", "http://good"})
			next := e.exec[0].hc.Transport
			e.exec[0].hc = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				res, err := next.RoundTrip(r)
				if err != nil {
					return nil, err
				}
				b, _ := io.ReadAll(res.Body)
				var rs []json.RawMessage
				if json.Unmarshal(b, &rs) == nil && len(rs) > 1 { // a batch: wrong count, order or numbers
					switch roll(5) {
					case 0:
						rs = rs[:len(rs)-1]
					case 1:
						rs = append(rs, rs...)
					case 2:
						rs[0] = bytes.Replace(rs[0], []byte(`"id":0`), []byte(`"id":1`), 1)
					case 3:
						rs[0] = bytes.Replace(rs[0], []byte(`"id":0`), []byte(`"id":-1`), 1)
					}
					b, _ = json.Marshal(rs)
				}
				res.Body = io.NopCloser(bytes.NewReader(b))
				return res, nil
			})}
			var wg sync.WaitGroup
			for _, x := range []tn.Tx{x30, x100, x150, y} {
				wg.Go(func() {
					start := time.Now()
					r := e.Check(t.Context(), claimFor(t, x))
					switch {
					case x.ID == y.ID && (r.Verdict == Proven || r.Verdict == False):
						t.Errorf("seed %d: forged payment is %s", seed, r.Verdict)
					case x.ID != y.ID && r.Verdict != Proven:
						t.Errorf("seed %d: true payment %d is %s (%.300s) after %s", seed, x.Value, r.Verdict, r.Reason, time.Since(start))
					}
					if d := time.Since(start); d > claimLimit+time.Second {
						t.Errorf("seed %d: took %s", seed, d)
					}
				})
			}
			wg.Wait()
			if s := e.Status(t.Context()); s.Action != Pay {
				t.Errorf("seed %d: status %s (%.200s)", seed, s.Action, s.Reason)
			}
			time.Sleep(5 * time.Minute)
		})
	}
}
