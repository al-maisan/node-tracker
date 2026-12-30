// Command guard-forge attacks the payout guard with forged claims and forged
// replies built from recorded real blocks, and checks every true claim too.
// It fails if a claim that is not exactly a real payment comes out PROVEN.
package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/replay"
)

type counts struct {
	Checks      int            `json:"checks"`
	Verdicts    map[string]int `json:"verdicts"`
	ClaimFalse  int            `json:"with_a_false_claim"`
	StillTrue   int            `json:"still_true_and_proven"` // the change left a real payment stated exactly
	FalseProven int            `json:"false_proven"`
	UnsafeFalse int            `json:"unsafe_false"` // FALSE although unseen ETH may have moved, or a true claim
	Unparsed    int            `json:"refused_as_malformed,omitempty"`
}

type example struct {
	Mutation string `json:"mutation"`
	Claim    string `json:"claim"`
	Verdict  string `json:"verdict"`
	Reason   string `json:"reason"`
}

type summary struct {
	Seed           uint64                        `json:"seed"`
	Workers        int                           `json:"workers"`
	Seconds        float64                       `json:"seconds"`
	Blocks         int                           `json:"recorded_blocks"`
	Payments       int                           `json:"real_payments"`
	Forgeries      int                           `json:"forgeries"`
	FalseClaims    int                           `json:"forgeries_with_a_false_claim"` // the others alter the reply to a true claim
	PerSecond      float64                       `json:"forgeries_per_second"`
	SignatureShare float64                       `json:"share_with_a_fresh_signature_check"`
	Signatures     int                           `json:"checks_with_a_fresh_signature_check"`
	MainnetSigs    int                           `json:"of_those_on_the_mainnet_recording"`
	Engines        int                           `json:"engines_started"`
	TrueClaims     int                           `json:"true_claims"`
	Refusals       int                           `json:"true_claims_not_proven"`
	FalseProven    int                           `json:"false_proven"`
	UnsafeFalse    int                           `json:"unsafe_false"`
	SharedIDs      int                           `json:"payment_id_collisions"`
	Families       map[string]map[string]*counts `json:"families"`
	Examples       []example                     `json:"examples,omitempty"`
}

// tally is one shard's result; run merges them.
type tally struct {
	fam              map[string]map[string]*counts
	sigs, main, engs int
	ids              map[string]string // payment_id to payment
	pay              map[string]string // payment to payment_id
	clash            int
	bad              []example
}

func newTally() *tally {
	return &tally{fam: map[string]map[string]*counts{}, ids: map[string]string{}, pay: map[string]string{}}
}

func (t *tally) at(family, name string) *counts {
	if t.fam[family] == nil {
		t.fam[family] = map[string]*counts{}
	}
	c := t.fam[family][name]
	if c == nil {
		c = &counts{Verdicts: map[string]int{}}
		t.fam[family][name] = c
	}
	return c
}

// check runs one claim and compares the answer with the truth.
func (t *tally) check(e *engine.Engine, tr *truth, final bool, family, name string, c *claim) engine.Verdict {
	n := t.at(family, name)
	n.Checks++
	key, holds := tr.holds(c)
	if !holds {
		n.ClaimFalse++
	}
	text := c.text()
	p, err := engine.ParseClaim(text)
	if err != nil {
		n.Unparsed++
		n.Verdicts[string(engine.CannotTell)]++
		if family == trueFamily {
			t.note(name, text, engine.CannotTell, err.Error())
		}
		return engine.CannotTell
	}
	res := e.Check(bg, p)
	n.Verdicts[string(res.Verdict)]++
	switch {
	case res.Verdict == engine.Proven && holds && final:
		n.StillTrue++
		if tr.reuse {
			break
		}
		if old, ok := t.ids[res.PaymentID]; res.PaymentID == "" || (ok && old != key) {
			t.clash++
		}
		if old, ok := t.pay[key]; ok && old != res.PaymentID {
			t.clash++
		}
		t.ids[res.PaymentID], t.pay[key] = key, res.PaymentID
	case res.Verdict == engine.Proven:
		n.FalseProven++
		t.note(family+"/"+name, text, res.Verdict, res.Reason)
	case res.Verdict == engine.False && !c.bad && (holds || (c.Asset == "ETH" && tr.loose[c.Tx])):
		n.UnsafeFalse++
		t.note(family+"/"+name, text, res.Verdict, res.Reason)
	case family == trueFamily && holds:
		t.note(name, text, res.Verdict, res.Reason)
	}
	return res.Verdict
}

func (t *tally) note(name string, text []byte, v engine.Verdict, reason string) {
	n := 0
	for _, e := range t.bad {
		if e.Mutation == name {
			n++
		}
	}
	if n < 2 {
		t.bad = append(t.bad, example{name, string(text), string(v), reason})
	}
}

const trueFamily = "true_claims"

type options struct {
	bundles, raw, out                        string
	seed                                     uint64
	workers                                  int
	claims, replies, both, signed, big, cold int
	control                                  bool
}

func main() {
	var o options
	flag.StringVar(&o.bundles, "bundles", "", "replay bundles, comma separated")
	flag.StringVar(&o.raw, "raw", "", "directory of recorded blocks (N.block.json.gz and N.receipts.json.gz)")
	flag.StringVar(&o.out, "out", "", "summary file (default: standard output)")
	flag.Uint64Var(&o.seed, "seed", 1, "seed; the same seed gives the same forgeries")
	flag.IntVar(&o.workers, "workers", 5, "goroutines")
	flag.IntVar(&o.claims, "claims", 2_300_000, "altered claims")
	flag.IntVar(&o.replies, "replies", 450_000, "altered replies")
	flag.IntVar(&o.both, "both", 260_000, "altered replies with matching roots, hashes and claims")
	flag.IntVar(&o.signed, "signed", 75_000, "altered claims and forged finality updates on a bundle, with the clock moved so that finality is verified anew each time")
	flag.IntVar(&o.big, "big", 1_000, "altered replies with whole mainnet blocks")
	flag.IntVar(&o.cold, "cold", 600, "forged header chains and proofs, each against a new engine")
	flag.BoolVar(&o.control, "control", false, "remove one payment in ten from the truth: the run must then fail")
	flag.Parse()
	debug.SetMemoryLimit(3 << 30)
	s, err := run(&o)
	if err == nil {
		var b []byte
		if b, err = json.MarshalIndent(s, "", " "); err == nil {
			if o.out == "" {
				fmt.Println(string(b))
			} else {
				err = os.WriteFile(o.out, append(b, '\n'), 0o644)
			}
		}
	}
	if err == nil && s.FalseProven > 0 {
		err = fmt.Errorf("%d false PROVEN", s.FalseProven)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "guard-forge:", err)
		os.Exit(1)
	}
}

const shardSize = 4000

func run(o *options) (*summary, error) {
	if o.workers < 1 || min(o.claims, o.replies, o.both, o.signed, o.big, o.cold) < 0 {
		return nil, errors.New("counts must not be negative, and workers must be positive")
	}
	start := time.Now()
	var blocks []*rpcBlock
	var worlds []*world
	if o.raw != "" {
		var err error
		if blocks, err = readRaw(o.raw); err != nil {
			return nil, err
		}
		for _, b := range blocks {
			w, err := rawWorld(b)
			if err != nil {
				return nil, err
			}
			worlds = append(worlds, w)
		}
	}
	var recs []*recording
	for _, f := range strings.FieldsFunc(o.bundles, func(r rune) bool { return r == ',' }) {
		rec, err := readBundle(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		recs = append(recs, rec)
		for _, w := range rec.worlds {
			worlds = append(worlds, w)
			if w.final {
				blocks = append(blocks, rec.block[w.name])
			}
		}
	}
	if len(blocks) == 0 {
		return nil, errors.New("want -raw or -bundles with at least one final block")
	}
	if (o.signed > 0 || o.big > 0 || o.cold > 0) && len(recs) == 0 {
		return nil, errors.New("-signed, -big and -cold need -bundles")
	}
	if o.control {
		for _, w := range worlds {
			for i, p := range w.pays.pays {
				if i%10 == 0 {
					delete(w.truth.pays, slot(p.tx, p.log))
				}
			}
		}
	}
	type job func(r *rand.Rand, t *tally) error
	var jobs []job
	add := func(total, size int, f func(r *rand.Rand, t *tally, n int) error) {
		for ; total > 0; total -= size {
			n := min(total, size)
			jobs = append(jobs, func(r *rand.Rand, t *tally) error { return f(r, t, n) })
		}
	}
	payments := 0
	for _, w := range worlds {
		payments += len(w.pays.pays)
		jobs = append(jobs, func(r *rand.Rand, t *tally) error { return trueClaims(t, w) })
	}
	add(o.claims, shardSize, func(r *rand.Rand, t *tally, n int) error { return alteredClaims(r, t, worlds, n) })
	add(o.replies, shardSize, func(r *rand.Rand, t *tally, n int) error { return alteredReplies(r, t, blocks, n, false) })
	add(o.both, shardSize, func(r *rand.Rand, t *tally, n int) error { return alteredReplies(r, t, blocks, n, true) })
	add(o.signed, shardSize/2, func(r *rand.Rand, t *tally, n int) error {
		return signedChecks(r, t, recs[r.IntN(len(recs))], blocks, n)
	})
	add(o.big, 50, func(r *rand.Rand, t *tally, n int) error { return bigReplies(r, t, recs[r.IntN(len(recs))], n) })
	add(o.cold, 25, func(r *rand.Rand, t *tally, n int) error { return coldChains(r, t, recs[r.IntN(len(recs))], blocks, n) })

	results, errs := make([]*tally, len(jobs)), make([]error, len(jobs))
	next := make(chan int)
	var wg sync.WaitGroup
	for range o.workers {
		wg.Go(func() {
			for i := range next {
				results[i] = newTally()
				errs[i] = jobs[i](rand.New(rand.NewPCG(o.seed, uint64(i))), results[i])
			}
		})
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	s := &summary{Seed: o.seed, Workers: o.workers, Blocks: len(blocks), Payments: payments, Families: map[string]map[string]*counts{}}
	merge(s, results)
	s.Seconds = time.Since(start).Seconds()
	s.PerSecond = float64(s.Forgeries) / s.Seconds
	s.SignatureShare = float64(s.Signatures) / float64(max(1, s.Forgeries))
	return s, nil
}

func merge(s *summary, results []*tally) {
	ids, pay := map[string]string{}, map[string]string{}
	all := newTally()
	for _, t := range results {
		all.absorb(t)
		for id, p := range t.ids {
			if (ids[id] != "" && ids[id] != p) || (pay[p] != "" && pay[p] != id) {
				s.SharedIDs++
			}
			ids[id], pay[p] = p, id
		}
		s.Signatures += t.sigs
		s.MainnetSigs += t.main
		s.Engines += t.engs
	}
	s.SharedIDs += all.clash
	s.Families, s.Examples = all.fam, all.bad
	for f, ms := range all.fam {
		for name, c := range ms {
			s.FalseProven += c.FalseProven
			s.UnsafeFalse += c.UnsafeFalse
			if f != trueFamily {
				s.Forgeries += c.Checks
				s.FalseClaims += c.ClaimFalse
				continue
			}
			s.TrueClaims += c.Checks
			if name != notFinal {
				s.Refusals += c.Checks - c.StillTrue
			}
		}
	}
}

// recording is a bundle with real mainnet signatures.
type recording struct {
	bundle *replay.Bundle
	block  map[string]*rpcBlock // by world name
	worlds []*world
	final  uint64
	update []byte
}

func readBundle(name string) (*recording, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	rec := &recording{bundle: new(replay.Bundle), block: map[string]*rpcBlock{}}
	if err := json.Unmarshal(b, rec.bundle); err != nil {
		return nil, err
	}
	var newest struct {
		Data struct {
			Fin struct {
				Execution struct {
					Number string `json:"block_number"`
				} `json:"execution"`
			} `json:"finalized_header"`
		} `json:"data"`
	}
	blocks, receipts := map[string][]byte{}, map[string][]byte{}
	for k, v := range rec.bundle.Replies {
		h := ""
		if i := strings.Index(k, `"params":["`); i >= 0 {
			h = k[i+11:]
			h = h[:strings.IndexByte(h, '"')]
		}
		switch {
		case strings.Contains(k, "/finality_update"):
			rec.update = []byte(v)
			if err := json.Unmarshal(rec.update, &newest); err != nil {
				return nil, err
			}
			if _, err := fmt.Sscan(newest.Data.Fin.Execution.Number, &rec.final); err != nil {
				return nil, fmt.Errorf("finalized block number: %w", err)
			}
		case strings.Contains(k, `"eth_getBlockByHash"`) && strings.HasSuffix(k, `true]}`):
			blocks[h] = []byte(v)
		case strings.Contains(k, `"eth_getBlockReceipts"`):
			receipts[h] = []byte(v)
		}
	}
	e, err := rec.engine(nil, nil)
	if err != nil {
		return nil, err
	}
	for _, h := range sortedKeys(blocks) {
		if receipts[h] == nil {
			continue
		}
		rb, err := parseBlock(blocks[h], receipts[h])
		if err != nil {
			return nil, err
		}
		w := &world{name: fmt.Sprintf("mainnet %d %s", rb.number, cmp.Or(rb.hash, h)), eng: e, truth: newTruth(rb), final: rb.number <= rec.final}
		w.pays.pays, w.pays.ghosts = rb.payments()
		rec.worlds, rec.block[w.name] = append(rec.worlds, w), rb
	}
	return rec, nil
}
