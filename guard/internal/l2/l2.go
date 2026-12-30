// Package l2 answers payment claims on layer-2 networks. A block counts only
// once the network's own contracts on Ethereum have accepted it, and that is
// read by storage proof from a finalized Ethereum block. Such a PROVEN is
// weaker than one on Ethereum: see Result.Trust.
package l2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const (
	claimTries  = 3
	blocksKept  = 128
	rootsKept   = 256
	viewsKept   = 2
	maxWalk     = 16_384    // blocks to follow by parent hash where no state proof is served
	maxViewAge  = time.Hour // older state could hide that a game was blacklisted
	clockMargin = time.Minute
)

// historyContract stores recent block hashes in state (EIP-2935).
var historyContract = eth.Address{0x00, 0x00, 0xf9, 0x08, 0x27, 0xf1, 0xc5, 0x3a, 0x10, 0xcb, 0x7a, 0x02, 0x33, 0x5b, 0x17, 0x53, 0x20, 0x00, 0x29, 0x35}

// Network checks claims on one layer-2 network. It is safe for concurrent use.
type Network struct {
	*spec
	l1, l2 *engine.Engine
	final  func(context.Context) (*eth.Header, beacon.Finality, error) // of l1; tests replace it
	now    func() time.Time

	goodAsk, goodReceipts, goodHeader, goodProof, goodL1, goodCode, goodLogs engine.Preferred

	blocks  flight[blockKey, *block]
	views   flight[eth.Hash, *view]
	roots   flight[eth.Hash, *root]
	headers flight[eth.Hash, *eth.Header]
	codes   flight[eth.Hash, eth.Bytes]
}

type blockKey struct {
	source *engine.Source
	hash   eth.Hash
}

// New answers for the network with this chain id, on top of an engine for
// Ethereum mainnet.
func New(l1 *engine.Engine, chain uint64, urls []string, hc *http.Client, now func() time.Time, log func(source, problem string)) (*Network, error) {
	if l1.ChainID() != 1 {
		return nil, errors.New("layer-2 networks need Ethereum mainnet")
	}
	s := specs[chain]
	if s == nil {
		return nil, fmt.Errorf("chain %d is not supported", chain)
	}
	r, err := engine.NewReader(beacon.Mainnet(), urls, hc, now, log)
	if err != nil {
		return nil, err
	}
	n := &Network{spec: s, l1: l1, l2: r, final: l1.Final, now: now}
	n.blocks.keep, n.views.keep, n.roots.keep, n.headers.keep, n.codes.keep = blocksKept, viewsKept, rootsKept, 4*rootsKept, 4*rootsKept
	return n, nil
}

// view is what the network's contracts say at one finalized Ethereum block.
type view struct {
	header *eth.Header
	final  beacon.Finality
	words  map[eth.Address]map[eth.Hash]eth.Hash

	games flight[eth.Address, *game]
	mu    sync.Mutex
	list  map[uint64]entry // the factory's games, by index

	confirmed flight[window, []eth.Hash] // Arbitrum
}

// root is a layer-2 block that Ethereum's contracts have accepted.
type root struct {
	header *eth.Header
	below  *engine.Engine
	how    string

	mu    sync.Mutex
	walks map[*engine.Source]chan struct{} // held while linking that source's blocks to it
}

func newRoot(e *engine.Engine, h *eth.Header, how string) (*root, error) {
	u, err := e.Under(h)
	return &root{header: h, below: u, how: how, walks: map[*engine.Source]chan struct{}{}}, err
}

// walk is one per source, so that a source with invented blocks holds up only
// itself.
func (r *root) walk(s *engine.Source) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.walks[s] == nil {
		r.walks[s] = make(chan struct{}, 1)
	}
	return r.walks[s]
}

// errPending means that the contracts have not accepted the block so far.
type errPending struct{ why string }

func (e errPending) Error() string { return e.why }

// Check answers one claim. Sources that could not be reached are asked again;
// wrong evidence is not.
func (n *Network) Check(ctx context.Context, c *engine.Claim) engine.Result {
	ctx, cancel := context.WithTimeout(ctx, claimLimit)
	defer cancel()
	for try := 1; ; try++ {
		r, again := n.checkOnce(ctx, c)
		if r.Verdict != engine.CannotTell || !again || try == claimTries {
			return r
		}
		select {
		case <-time.After(time.Duration(try) * time.Second):
		case <-ctx.Done():
			return r
		}
	}
}

func (n *Network) checkOnce(ctx context.Context, c *engine.Claim) (engine.Result, bool) {
	// Not named results: sources that answer late still write to these.
	again, best := false, engine.Result{ID: c.ID, Verdict: engine.CannotTell, Trust: "nothing was proven"}
	if c.ChainID != n.chain {
		best.Reason = fmt.Sprintf("this is a claim on chain %d, not %d", c.ChainID, n.chain)
		return best, false
	}
	v, err := n.view(ctx)
	if err != nil {
		best.Reason = "the state of " + n.name + "'s contracts on Ethereum is not proven or not usable: " + err.Error()
		return best, errors.Is(err, engine.ErrUnavailable)
	}
	var mu sync.Mutex
	errUndecided := errors.New("undecided")
	r, err := engine.Fetch(ctx, n.l2, &n.goodAsk, func(ctx context.Context, s *engine.Source) (engine.Result, error) {
		r, err := n.ask(ctx, s, v, c)
		if r.Verdict == engine.Proven || r.Verdict == engine.False {
			return r, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if best.Verdict != engine.NotYet && (r.Verdict == engine.NotYet || best.Reason == "") {
			best = r
		}
		again = again || errors.Is(err, engine.ErrUnavailable)
		return r, errUndecided
	})
	if err == nil {
		return r, false
	}
	mu.Lock()
	defer mu.Unlock()
	if best.Reason == "" {
		best.Reason = "no source answered in time"
	}
	return best, again
}

// ask judges the claim on a block from one source.
func (n *Network) ask(ctx context.Context, s *engine.Source, v *view, c *engine.Claim) (engine.Result, error) {
	res := engine.Result{ID: c.ID, Verdict: engine.CannotTell, Trust: "nothing was proven"}
	fail := func(reason string, err error) (engine.Result, error) {
		if err != nil {
			reason += ": " + err.Error()
			if !errors.Is(err, engine.ErrNull) {
				n.l2.Note(s, err)
			}
		}
		res.Reason = reason
		return res, err
	}
	var at struct {
		BlockHash *eth.Hash `json:"blockHash"`
	}
	if err := s.Call(ctx, &at, "eth_getTransactionReceipt", c.TxHash); err != nil {
		return fail("the transaction was not found", err)
	}
	if at.BlockHash == nil {
		return fail("the transaction was not found", engine.ErrNull)
	}
	hash := *at.BlockHash
	linked := false
	b, release, err := n.blocks.use(ctx, blockKey{s, hash}, false, func(ctx context.Context) (*block, error) { return n.fetchBlock(ctx, s, hash) })
	defer func() { release(linked) }()
	if err != nil {
		return fail("the block evidence is missing or invalid", err)
	}
	i := -1
	for k, t := range b.Txs {
		if t.ID == c.TxHash {
			i = k
		}
	}
	if i < 0 {
		return fail("the block named by the source does not hold the transaction", nil)
	}
	h := b.Header
	if t := int64(h.Time); t < 0 || t > n.now().Add(clockMargin).Unix() {
		return fail("the source served a block from the future", errors.New("served a block from the future"))
	}
	verdict, reason, id := n.judge(c, b, i)
	res.Block = &engine.BlockInfo{Number: uint64(h.Number), Hash: hash, Time: uint64(h.Time), TxPos: i, Source: s.Name()}
	res.Finality = &v.final
	r, err := n.accepted(ctx, v, h)
	var pending errPending
	if errors.As(err, &pending) {
		if verdict != engine.Proven {
			res.Reason = "not accepted on Ethereum yet, and so far it does not match: " + reason
			return res, nil
		}
		res.Verdict = engine.NotYet
		res.Reason = fmt.Sprintf("%s shows the payment in %s block %d, but %s", s.Name(), n.name, h.Number, pending.why)
		res.Trust = "only the word of one node of " + n.name + ": its contracts on Ethereum have not accepted this block"
		return res, nil
	}
	if err != nil {
		return fail("no accepted block could be proven that covers this one", err)
	}
	got, err := n.ancestor(ctx, s, r, uint64(h.Number))
	if err != nil {
		return fail("the block could not be linked to an accepted one", err)
	}
	if got != hash {
		return fail("the source served a block that is not in the accepted chain", errors.New("served a block outside the accepted chain"))
	}
	linked = true
	res.Verdict, res.Reason, res.PaymentID = verdict, reason, id
	res.Trust = fmt.Sprintf("WEAKER than a PROVEN on Ethereum. (1) Ethereum's finality: %s. (2) %s's contracts on Ethereum: as of block %d they accept this chain (%s), and whoever holds their upgrade keys can change what they accept. (3) %s",
		n.l1.Trust(v.final), n.name, v.header.Number, r.how, n.system)
	if verdict == engine.Proven {
		res.Reason = fmt.Sprintf("the payment is in a block of %s that its contracts on finalized Ethereum have accepted", n.name)
	}
	return res, nil
}

// ancestor proves the hash of block num, which s served, at or below r.
func (n *Network) ancestor(ctx context.Context, s *engine.Source, r *root, num uint64) (eth.Hash, error) {
	walk := r.walk(s)
	select { // claims under one root share the way
	case walk <- struct{}{}:
		defer func() { <-walk }()
	case <-ctx.Done():
		return eth.Hash{}, ctx.Err()
	}
	return r.below.Ancestor(ctx, num, n.ring, maxWalk, func(ctx context.Context, top *eth.Header, t uint64) (eth.Hash, error) {
		a, err := prove(ctx, n.l2, &n.goodProof, top, historyContract, word(t%n.ring))
		if err != nil {
			return eth.Hash{}, err
		}
		if a.slots[0] == (eth.Hash{}) {
			return eth.Hash{}, errors.New("the history contract does not have the block")
		}
		return a.slots[0], nil
	})
}

// accepted finds an accepted block at or after h.
func (n *Network) accepted(ctx context.Context, v *view, h *eth.Header) (*root, error) {
	if n.kind == arbitrum {
		return n.confirmed(ctx, v, h)
	}
	return n.resolved(ctx, v, h)
}

// view reads the contracts at the newest finalized Ethereum block. Every one
// must have the code, the implementation and the wiring that this version was
// checked against, so an upgrade stops all answers instead of being misread.
func (n *Network) view(ctx context.Context) (*view, error) {
	h, f, err := n.final(ctx)
	if err != nil {
		return nil, err
	}
	if age := n.now().Sub(time.Unix(int64(h.Time), 0)); age > maxViewAge {
		return nil, fmt.Errorf("the newest proven finality is %s old", age.Truncate(time.Second))
	}
	v, err := n.views.do(ctx, f.ExecHash, func(ctx context.Context) (*view, error) {
		v := &view{header: h, final: f, words: map[eth.Address]map[eth.Hash]eth.Hash{}, list: map[uint64]entry{}}
		v.games.keep, v.confirmed.keep = 4*rootsKept, maxWindows
		errs := make([]error, len(n.contracts))
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i, c := range n.contracts {
			wg.Go(func() {
				w, err := n.read(ctx, h, c)
				mu.Lock()
				defer mu.Unlock()
				v.words[c.addr], errs[i] = w, err
			})
		}
		wg.Wait()
		return v, errors.Join(errs...)
	})
	return v, err
}

// read proves the fields of one pinned contract and compares them.
func (n *Network) read(ctx context.Context, h *eth.Header, c contract) (map[eth.Hash]eth.Hash, error) {
	fields := append([]field(nil), c.fields...)
	if c.impl != (eth.Address{}) {
		fields = append(fields, field{slot: implSlot, size: 32, want: want(c.impl[:])})
	}
	if c.impl2 != (eth.Address{}) {
		fields = append(fields, field{slot: impl2Slot, size: 32, want: want(c.impl2[:])})
	}
	slots := make([]eth.Hash, len(fields))
	for i, f := range fields {
		slots[i] = f.slot
	}
	a, err := prove(ctx, n.l1, &n.goodL1, h, c.addr, slots...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.name, err)
	}
	if a.code != c.code {
		return nil, fmt.Errorf("%s: %w: its code changed", c.name, errChanged)
	}
	words := map[eth.Hash]eth.Hash{}
	for i, f := range fields {
		w := a.slots[i]
		words[f.slot] = w
		if f.pause {
			if t, now := number32(w), uint64(h.Time); t != 0 && (now < t || now-t < pauseExpiry) {
				return nil, fmt.Errorf("%s: %w", c.name, errPaused)
			}
		} else if f.want != nil && *f.want != f.cut(w) {
			return nil, fmt.Errorf("%s: %w: storage slot %s", c.name, errChanged, f.slot)
		}
	}
	return words, nil
}

var (
	errChanged = errors.New("it is not what this version was checked against (an upgrade?)")
	errPaused  = errors.New("the bridge is paused")
)
