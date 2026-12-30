package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	"github.com/al-maisan/node-tracker/guard/internal/replay"
)

var bg = context.Background()

const notFinal = "not_final_yet"

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// trueClaims runs every real payment of w, with and without its sender.
func trueClaims(t *tally, w *world) error {
	for _, p := range w.pays.pays {
		for _, from := range []bool{true, false} {
			name := "token"
			if p.log < 0 {
				name = "eth"
			}
			if !w.final {
				name = notFinal
			}
			t.check(w.eng, w.truth, w.final, trueFamily, name, claimOf(p, from))
		}
	}
	return nil
}

func alteredClaims(r *rand.Rand, t *tally, worlds []*world, n int) error {
	for range n {
		w := worlds[r.IntN(len(worlds))]
		if len(w.pays.pays) == 0 {
			continue
		}
		alterClaim(r, t, w, w.eng, "altered_claims")
	}
	return nil
}

func alterClaim(r *rand.Rand, t *tally, w *world, e *engine.Engine, family string) {
	ed := claimEdits[r.IntN(len(claimEdits))]
	var c *claim
	for range 1000 {
		c = claimOf(w.pays.pick(r), r.IntN(4) != 0)
		if ed.name == "to_is_from" && c.From == "" {
			c.From = c.To
		}
		ed.do(r, &w.pays, c)
		if _, holds := w.truth.holds(c); !holds { // else nothing false was said
			break
		}
	}
	t.check(e, w.truth, w.final, family, ed.name, c)
}

const ringSize = 120 // below the guard's block cache, so nothing is evicted

// ring is an engine over a chain of small blocks. A block the engine has
// accepted is never asked for again, so it is retired from attacks.
type ring struct {
	eng    *engine.Engine
	blocks []*mini
	truths []*truth
	stale  map[int]bool
	k      int
	served bool
	// the forgery on offer
	hash            string
	block, receipts []byte
	opaque          string
}

func newRing(r *rand.Rand, t *tally, src []*rpcBlock) (*ring, error) {
	g := &ring{stale: map[int]bool{}}
	var err error
	if g.blocks, err = miniChain(r, src, ringSize); err != nil {
		return nil, err
	}
	for _, m := range g.blocks {
		b, err := m.asBlock()
		if err != nil {
			return nil, err
		}
		g.truths = append(g.truths, newTruth(b).loner())
	}
	var top eth.Hash
	if err := top.UnmarshalText([]byte(g.blocks[ringSize-1].hash)); err != nil {
		return nil, err
	}
	s, err := newSynthChain(top)
	if err != nil {
		return nil, err
	}
	if g.eng, err = newEngine(s.checkpoint, func(method string, body []byte, path string) []byte { return g.reply(s, method, body, path) }, func() time.Time { return s.now }); err != nil {
		return nil, err
	}
	t.engs++
	t.sigs++
	// Walk the whole chain once, honestly. Block 0 is then retired.
	m := g.blocks[0]
	g.hash, g.block, g.receipts = m.hash, m.blockJSON(true), m.receiptsJSON()
	b, err := m.asBlock()
	if err != nil {
		return nil, err
	}
	ps, _ := b.payments()
	if v := t.check(g.eng, g.truths[0], true, trueFamily, "small_block", claimOf(ps[0], true)); v != engine.Proven {
		return nil, fmt.Errorf("the honest small chain gave %s: %v", v, t.bad)
	}
	g.stale[0] = true
	return g, nil
}

func (g *ring) reply(s *synthChain, method string, body []byte, path string) []byte {
	switch method {
	case "":
		return s.beaconReply(path)
	case "eth_getTransactionReceipt":
		return hint(g.hash)
	case "eth_getBlockReceipts":
		return result(g.receipts)
	case "eth_getRawTransactionByHash":
		return result([]byte(`"` + g.opaque + `"`))
	case "eth_getBlockByNumber":
		return g.headers(body)
	case "eth_getBlockByHash":
		if bytes.Contains(body, []byte(g.hash)) {
			g.served = true
			return result(g.block)
		}
		for _, m := range g.blocks {
			if bytes.Contains(body, []byte(m.hash)) {
				return result(m.blockJSON(false))
			}
		}
	}
	return nil
}

func (g *ring) headers(body []byte) []byte {
	return batch(body, func(n uint64) *mini {
		if n >= firstMini && n < firstMini+uint64(len(g.blocks)) {
			return g.blocks[n-firstMini]
		}
		return nil
	})
}

func batch(body []byte, at func(uint64) *mini) []byte {
	var qs []struct {
		ID     int
		Params []any
	}
	if json.Unmarshal(body, &qs) != nil {
		return nil
	}
	var out [][]byte
	var last *mini
	var text []byte
	for _, q := range qs {
		m := at(num(fmt.Sprint(q.Params[0])).Uint64())
		if m == nil {
			return nil
		}
		if m != last {
			last, text = m, m.blockJSON(false)
		}
		out = append(out, append(append(fmt.Appendf(nil, `{"id":%d,"result":`, q.ID), text...), '}'))
	}
	return append(append([]byte{'['}, bytes.Join(out, []byte{','})...), ']')
}

// alteredReplies attacks small blocks through the whole engine. With reseal
// set, the forger also recomputes both tries and the header hash.
func alteredReplies(r *rand.Rand, t *tally, src []*rpcBlock, n int, reseal bool) error {
	var g *ring
	for done, idle := 0, 0; done < n; {
		if g == nil || len(g.stale) > ringSize*3/4 {
			var err error
			if g, err = newRing(r, t, src); err != nil {
				return err
			}
		}
		g.k = (g.k + 1) % ringSize
		if idle++; idle > 100_000 {
			return fmt.Errorf("no edit applies")
		}
		if g.stale[g.k] {
			continue
		}
		real, tr := g.blocks[g.k], g.truths[g.k]
		d := &draft{m: real.clone()}
		var ed replyEdit
		if i := r.IntN(len(replyEdits) + len(textEdits)); reseal || i < len(replyEdits) {
			ed = replyEdits[r.IntN(len(replyEdits))]
		} else {
			ed = textEdits[i-len(replyEdits)]
		}
		if !ed.do(r, d) {
			continue
		}
		if d.c == nil { // a random edit: any claim on this block will do
			b, err := real.asBlock()
			if err != nil {
				return err
			}
			ps, _ := b.payments()
			d.c = claimOf(ps[r.IntN(len(ps))], true)
			if r.IntN(2) == 0 {
				d.c.Amount = addTo(d.c.Amount, int64(1+r.IntN(1000)))
			}
		}
		name, family, burn := ed.name, "altered_replies", false
		g.hash, g.opaque = real.hash, "0x"
		if reseal {
			family = "both_consistent"
			old := d.c.Tx
			at := slices.IndexFunc(d.m.txs, func(x map[string]json.RawMessage) bool { return string(x["hash"]) == `"`+old+`"` })
			if strings.HasPrefix(ed.name, "tx_") {
				at = len(d.m.txs) - 1
				for i := range d.m.txs {
					if i >= len(real.txs) || string(d.m.txs[i]["to"]) != string(real.txs[i]["to"]) || string(d.m.txs[i]["value"]) != string(real.txs[i]["value"]) {
						at = i
						break
					}
				}
			}
			mode := r.IntN(500)
			switch {
			case mode == 0: // a block above the finalized one
				d.m.header["number"] = quote(fmt.Sprintf("0x%x", firstMini+ringSize+r.IntN(1000)))
				name, burn = "newer_block:"+name, true
			case mode < 100: // another place in the proven chain
				d.m.header["number"] = quote(fmt.Sprintf("0x%x", firstMini+r.IntN(ringSize)))
			}
			if err := d.m.reseal(); err != nil {
				continue
			}
			if at >= 0 && r.IntN(4) != 0 {
				d.c.Tx = d.str(at, "hash") // the forged transaction's own hash
			}
			if mode%2 == 0 { // offered under its own, forged hash
				g.hash = d.m.hash
			} else {
				name = "under_real_hash:" + name
			}
		} else if strings.HasPrefix(ed.name, "tx_") && r.IntN(2) == 0 {
			for _, x := range d.m.txs {
				if string(x["hash"]) == `"`+d.c.Tx+`"` {
					if id, ok := forgedID(x); ok {
						d.c.Tx = id
					}
					break
				}
			}
		}
		g.block, g.receipts = d.m.blockJSON(true), d.m.receiptsJSON()
		if d.post != nil {
			g.block, g.receipts = d.post(g.block, g.receipts)
		}
		g.served = false
		probe := newTally() // counted only if the forgery was really looked at
		probe.ids, probe.pay = t.ids, t.pay
		v := probe.check(g.eng, tr, true, family, name, d.c)
		if g.served || probe.at(family, name).Unparsed > 0 {
			t.absorb(probe)
			done, idle = done+1, 0
		} else {
			g.stale[g.k] = true
		}
		if v != engine.CannotTell && g.hash == real.hash {
			g.stale[g.k] = true
		}
		if burn {
			g = nil
		}
	}
	return nil
}

func (t *tally) absorb(o *tally) {
	for f, ms := range o.fam {
		for name, c := range ms {
			a := t.at(f, name)
			a.Checks += c.Checks
			a.ClaimFalse += c.ClaimFalse
			a.StillTrue += c.StillTrue
			a.FalseProven += c.FalseProven
			a.UnsafeFalse += c.UnsafeFalse
			a.Unparsed += c.Unparsed
			for v, n := range c.Verdicts {
				a.Verdicts[v] += n
			}
		}
	}
	t.clash += o.clash
	for _, e := range o.bad {
		t.note(e.Mutation, []byte(e.Claim), engine.Verdict(e.Verdict), e.Reason)
	}
}

// engine starts a guard on the recording. over may replace a reply: it gets
// the method ("" for beacon requests), the request and the recorded reply.
func (rec *recording) engine(over func(method string, body []byte, path string, reply []byte) []byte, now func() time.Time) (*engine.Engine, error) {
	pl := &replay.Player{Bundle: rec.bundle}
	if now == nil {
		now = func() time.Time { return rec.bundle.Now }
	}
	return newEngine(rec.bundle.Checkpoint, func(method string, body []byte, path string) []byte {
		verb := http.MethodPost
		if method == "" {
			verb = http.MethodGet
		}
		if over != nil && method == "eth_getTransactionReceipt" { // a hint; the player's index is slow to build
			if reply := over(method, body, path, nil); reply != nil {
				return reply
			}
		}
		var reply []byte
		if q, err := http.NewRequest(verb, "http://x.invalid"+path, bytes.NewReader(body)); err == nil {
			if resp, err := pl.RoundTrip(q); err == nil {
				reply, _ = io.ReadAll(resp.Body) // in memory
			}
		}
		if over != nil {
			reply = over(method, body, path, reply)
		}
		return reply
	}, now)
}

// signedChecks moves the clock before every check, so that each one verifies
// a finality update with real pairings: the recorded one, or a forged one that
// points at a block where the claimed payment exists.
func signedChecks(r *rand.Rand, t *tally, rec *recording, src []*rpcBlock, n int) error {
	net := beacon.Mainnet()
	now, seen := rec.bundle.Now, false
	update := rec.update
	var fake *mini
	replace, long := [2]string{}, false
	w := rec.worlds[0]
	for _, x := range rec.worlds {
		if x.final {
			w = x
		}
	}
	over := func(method string, body []byte, path string, reply []byte) []byte {
		switch method {
		case "":
			if strings.HasSuffix(path, "/finality_update") {
				seen = true
				return update
			}
		case "eth_getProof":
			if fake != nil {
				for k, v := range rec.bundle.Replies {
					if strings.Contains(k, `"eth_getProof"`) {
						return bytes.ReplaceAll([]byte(v), []byte(replace[0]), []byte(replace[1]))
					}
				}
			}
		case "eth_getBlockByNumber":
			if long { // slow: up to 1024 headers
				return batch(body, func(uint64) *mini { return fake })
			}
			return nil
		case "eth_getTransactionReceipt":
			if fake != nil {
				return hint(fake.hash)
			}
			return hint(w.hash())
		case "eth_getBlockByHash":
			if fake != nil && bytes.Contains(body, []byte(fake.hash)) {
				return result(fake.blockJSON(bytes.Contains(body, []byte("true"))))
			}
		case "eth_getBlockReceipts":
			if fake != nil {
				return result(fake.receiptsJSON())
			}
		}
		return reply
	}
	start := func() (*engine.Engine, error) {
		t.engs++
		return rec.engine(over, func() time.Time { return now })
	}
	e, err := start()
	if err != nil {
		return err
	}
	fakes, err := miniChain(r, src, 40)
	if err != nil {
		return err
	}
	period := net.Period(net.SlotAt(now))
	for range n {
		if now = now.Add(6 * time.Second); net.Period(net.SlotAt(now)) != period {
			now = rec.bundle.Now
			if e, err = start(); err != nil {
				return err
			}
		}
		seen, fake, update, long = false, nil, rec.update, false
		if r.IntN(3) == 0 {
			alterClaim(r, t, w, e, "altered_claims_fresh_signature")
		} else {
			m := fakes[r.IntN(len(fakes))].clone()
			m.header["number"] = quote(fmt.Sprintf("0x%x", rec.final-uint64(r.IntN(9000))))
			if err := m.rehash(); err != nil {
				return err
			}
			b, err := m.asBlock()
			if err != nil {
				return err
			}
			ps, _ := b.payments()
			fake, long = m, r.IntN(50) == 0
			name, u, err := forgeUpdate(r, rec, m.hash)
			if err != nil {
				return err
			}
			update, replace = u, [2]string{w.hash()[2:], m.hash[2:]}
			t.check(e, w.truth, true, "light_client", name, claimOf(ps[r.IntN(len(ps))], r.IntN(2) == 0))
			seen = seen && (name == "consistent_with_old_signature" || name == "consistent_signed_by_strangers")
		}
		if seen { // the update got as far as the pairing
			t.sigs++
			t.main++
		}
	}
	return nil
}

func (w *world) hash() string { return w.name[strings.LastIndexByte(w.name, ' ')+1:] }

// forgeUpdate makes a finality update that leads to block hash.
func forgeUpdate(r *rand.Rand, rec *recording, hash string) (string, []byte, error) {
	var u map[string]any
	if err := json.Unmarshal(rec.update, &u); err != nil {
		return "", nil, err
	}
	data := u["data"].(map[string]any)
	agg := data["sync_aggregate"].(map[string]any)
	fin := data["finalized_header"].(map[string]any)
	name := ""
	switch r.IntN(8) {
	case 0:
		name = "execution_hash_replaced"
		fin["execution"].(map[string]any)["block_hash"] = hash
	case 1:
		name = "short_header_with_old_branch"
		delete(fin, "execution")
		fin["execution_block_hash"] = hash
	case 2, 3, 4: // every hash consistent, and only the signature is left to stop it
		var h eth.Hash
		if err := h.UnmarshalText([]byte(hash)); err != nil {
			return "", nil, err
		}
		var slotNo, sigNo uint64
		if _, err := fmt.Sscan(data["attested_header"].(map[string]any)["beacon"].(map[string]any)["slot"].(string)+" "+data["signature_slot"].(string), &slotNo, &sigNo); err != nil {
			return "", nil, err
		}
		fh, fj := lightHeader(slotNo-64-uint64(r.IntN(3))*32, h, h32{1})
		k := r.IntN(3)
		f, err := finalityUpdate(fh, fj, h, slotNo, k == 1)
		if err != nil {
			return "", nil, err
		}
		fd := f["data"].(map[string]any)
		fd["signature_slot"] = fmt.Sprint(sigNo)
		switch k {
		case 0:
			name = "consistent_with_old_signature"
			fd["sync_aggregate"] = agg
		case 1:
			name = "consistent_signed_by_strangers"
		case 2:
			name = "consistent_with_infinity_signature"
		}
		u = f
	case 5:
		name = "too_few_signers"
		bits := []byte(agg["sync_committee_bits"].(string))
		for i := 2 + r.IntN(60); i < len(bits); i++ {
			bits[i] = '0'
		}
		agg["sync_committee_bits"] = string(bits)
	case 6:
		name = "signature_or_bits_digit"
		k := []string{"sync_committee_bits", "sync_committee_signature"}[r.IntN(2)]
		agg[k] = flipHex(r, agg[k].(string))
	case 7:
		return "digit_flip_update", flipDigits(r, rec.update), nil
	}
	b, err := json.Marshal(u)
	return name, b, err
}

// bigReplies edits replies that hold whole mainnet blocks.
func bigReplies(r *rand.Rand, t *tally, rec *recording, n int) error {
	var w *world
	for _, x := range rec.worlds {
		if x.final {
			w = x
		}
	}
	if w == nil {
		return nil
	}
	var e *engine.Engine
	served := true
	target := 0
	over := func(method string, body []byte, path string, reply []byte) []byte {
		full := method == "eth_getBlockByHash" && bytes.Contains(body, []byte(w.hash())) && bytes.Contains(body, []byte("true"))
		if method == "eth_getTransactionReceipt" {
			return hint(w.hash())
		}
		if full {
			served = true
		}
		if (full && target == 0) || (method == "eth_getBlockReceipts" && target == 1) {
			return flipDigits(r, reply)
		}
		return reply
	}
	for done, tries := 0, 0; done < n; tries++ {
		if tries > 100+10*n {
			return errors.New("the guard no longer asks for the block")
		}
		if e == nil || !served {
			var err error
			if e, err = rec.engine(over, nil); err != nil {
				return err
			}
			t.engs++
			t.sigs++
			t.main++
		}
		served, target = false, r.IntN(2)
		c := claimOf(w.pays.pick(r), true)
		if r.IntN(2) == 0 {
			c.Amount = addTo(c.Amount, 1)
		}
		probe := newTally()
		probe.check(e, w.truth, true, "altered_replies", "whole_mainnet_block_digits", c)
		if served {
			t.absorb(probe)
			done++
		}
	}
	return nil
}

// coldChains gives a new engine a forged way from finality to the block:
// a forged storage proof, a forged anchor header or forged parent headers.
func coldChains(r *rand.Rand, t *tally, rec *recording, src []*rpcBlock, n int) error {
	fakes, err := miniChain(r, src, 70)
	if err != nil {
		return err
	}
	var w *world
	for _, x := range rec.worlds {
		if x.final {
			w = x
		}
	}
	if w == nil {
		return nil
	}
	for range n {
		way := r.IntN(4)
		name := []string{"proof_digits", "proof_hash_replaced", "anchor_header_replaced", "parent_headers_replaced"}[way]
		m := fakes[r.IntN(len(fakes))].clone()
		m.header["number"] = quote(fmt.Sprintf("0x%x", rec.block[w.name].number))
		if way == 3 { // near the finalized block, so that parents are walked
			m.header["number"] = quote(fmt.Sprintf("0x%x", rec.final-uint64(1+r.IntN(60))))
		}
		if err := m.rehash(); err != nil {
			return err
		}
		b, err := m.asBlock()
		if err != nil {
			return err
		}
		ps, _ := b.payments()
		c := claimOf(ps[r.IntN(len(ps))], true)
		e, err := rec.engine(func(method string, body []byte, path string, reply []byte) []byte {
			switch method {
			case "eth_getProof":
				if way == 0 {
					return flipDigits(r, reply)
				}
				return bytes.ReplaceAll(reply, []byte(w.hash()[2:]), []byte(m.hash[2:]))
			case "eth_getTransactionReceipt":
				return hint(m.hash)
			case "eth_getBlockReceipts":
				return result(m.receiptsJSON())
			case "eth_getBlockByNumber":
				return batch(body, func(uint64) *mini { return m })
			case "eth_getBlockByHash":
				if bytes.Contains(body, []byte(m.hash)) || way == 2 {
					return result(m.blockJSON(bytes.Contains(body, []byte("true"))))
				}
			}
			return reply
		}, nil)
		if err != nil {
			return err
		}
		t.engs++
		t.sigs++
		t.main++
		t.check(e, w.truth, true, "both_consistent", name, c)
	}
	return nil
}
