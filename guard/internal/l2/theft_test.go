package l2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// On 18 April 2026, poisoned nodes told a bridge's verifier that 116,500 rsETH
// had left Unichain. They had not, and the bridge paid out about $290 million.
// This replays that lie, not the break-in: a real Unichain block in which one
// receipt is changed to report the burn, with all hashes made to fit.
// Contracts and amount: docs/facts.md, section 1.
func TestRsETHTheft(t *testing.T) {
	const (
		rsETH  = "0xc3eacf0612346366db554c991d7858716db09f58"
		amount = "116500000000000000000000"
		holder = "0x00000000000000000000000000000000000000aa"
		nobody = "0x0000000000000000000000000000000000000000" // a burn
	)
	fx := load(t, 130)
	var real struct {
		TxHash   eth.Hash `json:"tx_hash"`
		LogIndex uint64   `json:"log_index"`
	}
	if err := json.Unmarshal(fx.claim(t, "token"), &real); err != nil {
		t.Fatal(err)
	}
	claim := fmt.Appendf(nil, `{"chain_id":130,"asset":"%s","tx_hash":"%s","log_index":%d,"from":"%s","to":"%s","amount":"%s"}`,
		rsETH, real.TxHash, real.LogIndex, holder, nobody, amount)
	forged, hash := forge(t, fx, real.TxHash, real.LogIndex, func(log map[string]any) {
		log["address"] = rsETH
		log["topics"] = []string{"0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef", "0x" + strings.Repeat("0", 24) + holder[2:], "0x" + strings.Repeat("0", 24) + nobody[2:]}
		units, _ := new(big.Int).SetString(amount, 10)
		log["data"] = fmt.Sprintf("0x%064x", units)
	})
	poisoned := (&fixture{L2: forged}).l2()
	var told atomic.Int32 // how often a poisoned node served the forged burn
	poisoned.Edit = func(method string, b []byte) []byte {
		if method == "eth_getBlockReceipts" {
			told.Add(1)
		}
		return b
	}
	rt := hosts{"l1": fx.l1(), "b": fx.l1(), "poisoned": poisoned, "poisoned2": poisoned, "honest": fx.l2()}

	// The control: the lie is good enough for whoever believes the node.
	n := network(t, fx, rt, "http://poisoned")
	b, err := engine.Fetch(t.Context(), n.l2, new(engine.Preferred), func(ctx context.Context, s *engine.Source) (*block, error) {
		return n.fetchBlock(ctx, s, hash)
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := engine.ParseClaim(claim)
	if err != nil {
		t.Fatal(err)
	}
	for i, x := range b.txs {
		if v, why, _ := n.judge(c, b, i); x.ID == real.TxHash && v != engine.Proven {
			t.Fatalf("the forged block does not show the burn: %s (%s)", v, why)
		}
	}

	for name, s := range map[string]struct {
		nodes []string
		want  engine.Verdict
	}{
		"one poisoned node":                   {[]string{"http://poisoned"}, engine.CannotTell},
		"two poisoned nodes, the others down": {[]string{"http://down", "http://poisoned", "http://down2", "http://poisoned2"}, engine.CannotTell},
		"an honest node after the poisoned":   {[]string{"http://poisoned", "http://poisoned2", "http://honest"}, engine.False},
		"an honest node before the poisoned":  {[]string{"http://honest", "http://poisoned", "http://poisoned2"}, engine.False},
	} {
		told.Store(0)
		r := check(t, network(t, fx, rt, s.nodes...), claim)
		if s.want == engine.CannotTell && told.Load() == 0 {
			t.Errorf("%s: the forged burn was never looked at", name)
		}
		if r.Verdict != s.want {
			t.Errorf("%s: %s (%s), want %s", name, r.Verdict, r.Reason, s.want)
		}
		t.Logf("%s: %s (%s), lie served %d times", name, r.Verdict, r.Reason, told.Load())
	}
}

// forge changes one log of a recorded block and makes the receipts root and
// the block's hash fit. It returns what a node that serves the result replies.
func forge(t testing.TB, fx *fixture, tx eth.Hash, logIndex uint64, change func(log map[string]any)) (map[string]string, eth.Hash) {
	t.Helper()
	out := map[string]string{}
	for k, v := range fx.L2 {
		out[k] = v
	}
	for k, v := range fx.L2 {
		if !strings.Contains(k, `"eth_getBlockByHash"`) || !strings.Contains(k, "true") || !strings.Contains(v, tx.String()) {
			continue
		}
		var h struct{ Result eth.Header }
		var m struct{ Result map[string]any }
		if err := json.Unmarshal([]byte(v), &h); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			t.Fatal(err)
		}
		old := h.Result.ComputeHash()
		for rk, rv := range fx.L2 {
			if !strings.Contains(rk, `"eth_getBlockReceipts"`) || !strings.Contains(rk, old.String()) {
				continue
			}
			var recs struct{ Result []map[string]any }
			if err := json.Unmarshal([]byte(rv), &recs); err != nil {
				t.Fatal(err)
			}
			first, changed := uint64(0), false
			for _, r := range recs.Result {
				logs := r["logs"].([]any)
				if r["transactionHash"] == tx.String() && logIndex-first < uint64(len(logs)) {
					change(logs[logIndex-first].(map[string]any))
					changed = true
				}
				first += uint64(len(logs))
			}
			if !changed {
				t.Fatal("log not found")
			}
			body, err := json.Marshal(map[string]any{"id": 1, "result": recs.Result})
			if err != nil {
				t.Fatal(err)
			}
			var typed struct{ Result []*receipt }
			if err := json.NewDecoder(bytes.NewReader(body)).Decode(&typed); err != nil {
				t.Fatal(err)
			}
			enc := make([][]byte, len(typed.Result))
			for i, r := range typed.Result {
				if enc[i], err = r.encode(); err != nil {
					t.Fatal(err)
				}
			}
			h.Result.ReceiptsRoot = eth.ListRoot(enc)
			hash := h.Result.ComputeHash()
			m.Result["receiptsRoot"], m.Result["hash"] = h.Result.ReceiptsRoot, hash
			whole, err := json.Marshal(map[string]any{"id": 1, "result": m.Result})
			if err != nil {
				t.Fatal(err)
			}
			delete(out, k)
			delete(out, rk)
			out[strings.Replace(k, old.String(), hash.String(), 1)] = string(whole)
			out[strings.Replace(rk, old.String(), hash.String(), 1)] = string(body)
			// The node also names the forged block when asked for the transaction.
			for k, v := range out {
				if strings.Contains(k, tx.String()) {
					out[k] = strings.ReplaceAll(v, old.String(), hash.String())
				}
			}
			return out, hash
		}
	}
	t.Fatal("block not found in the recording")
	return nil, eth.Hash{}
}
