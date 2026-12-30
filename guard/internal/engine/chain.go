package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const (
	updatesPerCall = 16
	refreshEvery   = 6 * time.Second
	historyWindow  = 8191 // blocks kept by the EIP-2935 contract
	shortWalk      = 64   // below this, walk parents instead of asking for a proof
	batchSize      = 32
	maxAnchorHops  = 400
	followLimit    = 60 * time.Second // per source and refresh
	followGrace    = 3 * time.Second
	linksKept      = 300_000
	prunedFor      = 5 * time.Minute
	mustLink       = 512 // blocks; closer finalized blocks must be linked to each other
)

// historyContract stores recent block hashes in state (EIP-2935).
var historyContract = eth.Address{0x00, 0x00, 0xf9, 0x08, 0x27, 0xf1, 0xc5, 0x3a, 0x10, 0xcb, 0x7a, 0x02, 0x33, 0x5b, 0x17, 0x53, 0x20, 0x00, 0x29, 0x35}

// syncFinality brings the light client up to date. All beacon sources are
// asked at once; one valid answer is enough, slower ones get a short grace.
func (e *Engine) syncFinality(ctx context.Context) error {
	e.syncMu.Lock()
	if e.syncing == nil && e.now().Sub(e.synced) < refreshEvery {
		e.syncMu.Unlock()
		return nil
	}
	if e.syncing == nil {
		run := &syncRun{done: make(chan struct{})}
		e.syncing = run
		go func() { // detached: one caller's deadline must not fail the others
			run.err = e.refresh()
			e.syncMu.Lock()
			if run.err == nil {
				e.synced = e.now()
			}
			e.syncing = nil
			e.syncMu.Unlock()
			close(run.done)
		}()
	}
	run := e.syncing
	e.syncMu.Unlock()
	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return errors.New("finality refresh took too long")
	}
}

// CatchUp follows finality up to the present. From an old checkpoint that
// takes longer than one claim may wait, so call it once before the first.
func (e *Engine) CatchUp(ctx context.Context) error {
	for {
		before := e.store.NextNeeded()
		err := e.syncFinality(ctx)
		if err == nil || ctx.Err() != nil || errors.Is(err, beacon.ErrConflict) {
			return err
		}
		if e.store.NextNeeded() == before { // no progress
			return err
		}
	}
}

// measureGap keeps the longest time for which finality was not followed: from
// the checkpoint to the start, or over an interruption.
func (e *Engine) measureGap(f beacon.Finality) {
	for gap := int64(e.now().Sub(e.net.SlotTime(f.Slot))); ; {
		old := e.gap.Load()
		if gap <= old || e.gap.CompareAndSwap(old, gap) {
			return
		}
	}
}

type syncRun struct {
	done chan struct{}
	err  error
}

func (e *Engine) refresh() error {
	out := make(chan error, len(e.beacons))
	running := 0
	for _, s := range e.beacons {
		if !s.following.CompareAndSwap(false, true) {
			continue // still busy with the last refresh
		}
		running++
		go func() {
			defer s.following.Store(false)
			ctx, cancel := context.WithTimeout(context.Background(), followLimit)
			defer cancel()
			err := e.follow(ctx, s)
			e.note(s, err)
			if err != nil {
				err = fmt.Errorf("%s: %w", s.name, err)
			}
			out <- err
		}()
	}
	var errs []error
	var grace <-chan time.Time
	good := false
	for ; running > 0; running-- {
		select {
		case err := <-out:
			if err != nil {
				errs = append(errs, err)
			} else if !good {
				good, grace = true, time.After(followGrace)
			}
		case <-grace:
			return e.store.Conflict()
		}
	}
	if err := e.store.Conflict(); err != nil || good {
		return err
	}
	if len(errs) == 0 {
		return errors.New("every beacon source is still busy")
	}
	return fmt.Errorf("no beacon source gave a valid finality update: %w", errors.Join(errs...))
}

// follow takes one source's view, from the checkpoint if need be.
func (e *Engine) follow(ctx context.Context, s *source) error {
	if _, ok := e.store.Latest(); !ok {
		b, err := s.bootstrap(ctx, e.checkpoint)
		if err != nil {
			return err
		}
		if err := e.store.Bootstrap(e.checkpoint, b); err != nil {
			return err
		}
	}
	if f, ok := e.store.Latest(); ok {
		e.measureGap(f)
	}
	current := e.net.Period(e.net.SlotAt(e.now()))
	for p := e.store.NextNeeded(); p <= current; {
		// The update of period p-1 names the committee of period p.
		us, err := s.updates(ctx, p-1, int(min(current-p+1, updatesPerCall)))
		if err != nil {
			return err
		}
		start := p
		for _, u := range us {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, err := e.store.Apply(u); errors.Is(err, beacon.ErrExpired) {
				continue // another source was faster
			} else if err != nil {
				return fmt.Errorf("update: %w", err)
			}
			next := e.store.NextNeeded()
			if next <= p {
				break // repeated or useless
			}
			p = next
		}
		p = e.store.NextNeeded()
		if p <= start {
			break // not published yet; the finality update decides
		}
	}
	u, err := s.finality(ctx)
	if err != nil {
		return err
	}
	if _, err := e.store.Apply(u); errors.Is(err, beacon.ErrUnknownCommittee) {
		return fmt.Errorf("the source lacks the light-client update of period %d; use another beacon source or a newer checkpoint", e.store.NextNeeded()-1)
	} else if err != nil {
		return fmt.Errorf("finality update: %w", err)
	}
	return nil
}

// link is a proven block hash and the signatures it rests on.
type link struct {
	hash  eth.Hash
	final beacon.Finality
}

type anchor struct {
	header *eth.Header
	final  beacon.Finality
}

// chain is the finalized execution chain as far as it has been proven.
type chain struct {
	mu      sync.RWMutex
	links   map[uint64]link     // proven canonical and final
	anchors map[uint64]anchor   // blocks that others are proven from
	seen    map[eth.Hash]uint64 // finalized hashes already linked: their numbers
}

func newChain() *chain {
	return &chain{links: map[uint64]link{}, anchors: map[uint64]anchor{}, seen: map[eth.Hash]uint64{}}
}

// add records a proven header. It returns the height at which the header
// contradicts what was proven before, if any.
func (c *chain) add(h *eth.Header, hash eth.Hash, f beacon.Finality, keep bool) (at uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := uint64(h.Number)
	if old, has := c.links[n]; has && old.hash != hash {
		return n, false
	}
	if n > 0 {
		if old, has := c.links[n-1]; has && old.hash != h.ParentHash {
			return n - 1, false
		}
	}
	if len(c.links) > linksKept {
		clear(c.links)
		for k, a := range c.anchors {
			c.links[k] = link{a.header.ComputeHash(), a.final}
		}
	}
	if _, has := c.links[n]; !has {
		c.links[n] = link{hash, f}
	}
	if _, has := c.links[n-1]; !has && n > 0 {
		c.links[n-1] = link{h.ParentHash, f}
	}
	if _, has := c.anchors[n]; !has && keep {
		c.anchors[n] = anchor{h, f}
	}
	return 0, true
}

func (e *Engine) addProven(h *eth.Header, hash eth.Hash, f beacon.Finality, keep bool) error {
	if at, ok := e.chain.add(h, hash, f, keep); !ok {
		return e.store.Contradict(fmt.Sprintf("execution block %d has two hashes", at))
	}
	return nil
}

func (c *chain) link(n uint64) (link, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	l, ok := c.links[n]
	return l, ok
}

// above is the lowest anchor at or over n.
func (c *chain) above(n uint64) (best anchor, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for k, a := range c.anchors {
		if k >= n && (!ok || k < uint64(best.header.Number)) {
			best, ok = a, true
		}
	}
	return best, ok
}

// headerByHash fetches a header and checks that it hashes to hash.
func (e *Engine) headerByHash(ctx context.Context, s *source, hash eth.Hash) (*eth.Header, error) {
	h := new(eth.Header)
	if err := s.call(ctx, h, "eth_getBlockByHash", hash, false); err != nil {
		return nil, err
	}
	return h, h.Check(hash)
}

// recentFinals are the finalized blocks of the last two periods, newest
// first, and whether all of them are linked already.
func (e *Engine) recentFinals() (fs []beacon.Finality, linked bool) {
	latest, _ := e.store.Latest()
	linked = true
	e.chain.mu.RLock()
	defer e.chain.mu.RUnlock()
	for _, f := range e.store.Finals() {
		if e.net.Period(f.Slot)+1 >= e.net.Period(latest.Slot) {
			fs = append(fs, f)
			_, ok := e.chain.seen[f.ExecHash]
			linked = linked && ok
		}
	}
	slices.SortFunc(fs, func(a, b beacon.Finality) int { return cmp.Compare(b.Slot, a.Slot) })
	return fs, linked
}

// loadAnchors links the recent finalized blocks. They must all lie on one
// chain; otherwise validators have signed two. s.walk is held.
func (e *Engine) loadAnchors(ctx context.Context, s *source) error {
	fs, linked := e.recentFinals()
	if linked {
		return nil
	}
	s.batch.Store(batchSize) // a passing error may have shrunk it
	var top *anchor
	for _, f := range fs {
		e.chain.mu.RLock()
		n, done := e.chain.seen[f.ExecHash]
		if done && top == nil {
			if a, ok := e.chain.anchors[n]; ok {
				top = &a
			}
		}
		e.chain.mu.RUnlock()
		if done {
			continue
		}
		h, err := e.header(ctx, s, f.ExecHash)
		if err != nil {
			return fmt.Errorf("finalized header: %w", err)
		}
		if top == nil {
			// The newest anchor must be on one chain with the newest known one.
			if err := e.descends(ctx, s, anchor{h, f}); err != nil {
				return err
			}
			top = &anchor{h, f}
		} else {
			if uint64(h.Number) > uint64(top.header.Number) {
				return e.store.Contradict("an older finalized block is higher than a newer one")
			}
			l, err := e.descend(ctx, s, *top, uint64(h.Number), false)
			if err != nil && !errors.Is(err, errFar) {
				return fmt.Errorf("linking finalized blocks: %w", err)
			}
			if err == nil && l != f.ExecHash {
				return e.store.Contradict(fmt.Sprintf("execution block %d has two hashes", h.Number))
			}
		}
		if err := e.see(h, f); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) see(h *eth.Header, f beacon.Finality) error {
	if err := e.addProven(h, f.ExecHash, f, true); err != nil {
		return err
	}
	e.chain.mu.Lock()
	e.chain.seen[f.ExecHash] = uint64(h.Number)
	e.chain.mu.Unlock()
	return nil
}

// loadNear loads the first finalized block after slot, to shorten the way to
// an old block. It is only a help: failure just means a longer way.
func (e *Engine) loadNear(ctx context.Context, s *source, slot uint64) error {
	var near *beacon.Finality
	for _, f := range e.store.Finals() {
		if f.Slot > slot && (near == nil || f.Slot < near.Slot) {
			near = &f
		}
	}
	if near == nil {
		return nil
	}
	e.chain.mu.RLock()
	_, done := e.chain.seen[near.ExecHash]
	e.chain.mu.RUnlock()
	if done {
		return nil
	}
	h, err := e.header(ctx, s, near.ExecHash)
	if err != nil {
		return nil
	}
	return e.see(h, *near)
}

// descends checks that a, not yet recorded, and the highest known anchor are
// on one chain if both are recent. Another claim may have linked a newer
// finalized block in the meantime, so either can be the ancestor.
func (e *Engine) descends(ctx context.Context, s *source, a anchor) error {
	e.chain.mu.RLock()
	var old *anchor
	for _, k := range e.chain.anchors {
		if old == nil || k.header.Number > old.header.Number {
			old = &k
		}
	}
	e.chain.mu.RUnlock()
	if old == nil {
		return nil
	}
	lo, hi := *old, a
	if lo.final.Slot > hi.final.Slot {
		lo, hi = hi, lo
	}
	if e.net.Period(lo.final.Slot)+1 < e.net.Period(hi.final.Slot) {
		return nil
	}
	if lo.header.Number > hi.header.Number {
		return e.store.Contradict("a newer finalized block is lower than an older one")
	}
	got, err := e.descend(ctx, s, hi, uint64(lo.header.Number), false)
	if errors.Is(err, errFar) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("linking finalized blocks: %w", err)
	}
	if got != lo.header.ComputeHash() {
		return e.store.Contradict(fmt.Sprintf("execution block %d has two hashes", lo.header.Number))
	}
	return nil
}

// errFar means that linking two finalized blocks needs a state proof that no
// source has. That check only finds contradictions, so it may be skipped.
var errFar = errors.New("no source has the state proof for a link this long")

var errAboveFinal = errors.New("block is newer than the finalized one")

// canonical proves the hash of the block at h's height in the finalized
// chain. Only the number and time of h are used, and neither is trusted.
func (e *Engine) canonical(ctx context.Context, s *source, h *eth.Header) (link, error) {
	n := uint64(h.Number)
	if l, ok := e.chain.link(n); ok {
		if _, linked := e.recentFinals(); linked {
			return l, nil
		}
	}
	select { // claims of one day share one walk; other sources are not held up
	case s.walk <- struct{}{}:
		defer func() { <-s.walk }()
	case <-ctx.Done():
		return link{}, ctx.Err()
	}
	if err := e.loadAnchors(ctx, s); err != nil {
		return link{}, err
	}
	if l, ok := e.chain.link(n); ok {
		return l, nil
	}
	if t := int64(h.Time); t > 0 {
		if err := e.loadNear(ctx, s, e.net.SlotAt(time.Unix(t, 0))); err != nil {
			return link{}, err
		}
	}
	a, ok := e.chain.above(n)
	if !ok {
		return link{}, errAboveFinal
	}
	hash, err := e.descend(ctx, s, a, n, true)
	return link{hash, a.final}, err
}

// descend proves the hash of block n, an ancestor of a. With record, a is
// itself linked, and so is everything on the way.
func (e *Engine) descend(ctx context.Context, s *source, a anchor, n uint64, record bool) (eth.Hash, error) {
	proofs := true // until no source has one: lower blocks have even older state
	for range maxAnchorHops {
		top := uint64(a.header.Number)
		switch {
		case n == top:
			return a.header.ComputeHash(), nil
		case n+1 == top:
			return a.header.ParentHash, nil
		case top-n > shortWalk && proofs && !e.noState.covers(top, e.now()):
			t := max(n, top-min(top, historyWindow))
			hash, err := e.history(ctx, s, a.header, t)
			if err != nil {
				proofs = false
				if ctx.Err() == nil && !errors.Is(err, errUnavailable) {
					e.noState.set(top, e.now())
				}
			} else {
				if t == n {
					return hash, nil
				}
				if h, err := e.header(ctx, s, hash); err == nil {
					if record {
						if err := e.addProven(h, hash, a.final, true); err != nil {
							return eth.Hash{}, err
						}
					}
					a.header = h
					continue
				}
			}
			if ctx.Err() != nil {
				return eth.Hash{}, ctx.Err()
			}
		}
		if !record && top-n > mustLink {
			return eth.Hash{}, errFar
		}
		low, err := e.walkBack(ctx, s, a, max(n, top-min(top, 8*batchSize)), record)
		if err != nil {
			return eth.Hash{}, err
		}
		a.header = low
	}
	return eth.Hash{}, errors.New("block is too far from a proven one")
}

// pruned remembers up to which block no source has the state, so that walking
// far back does not ask again at every step and for every claim.
type pruned struct {
	mu    sync.Mutex
	block uint64
	until time.Time
}

func (p *pruned) covers(block uint64, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return block <= p.block && now.Before(p.until)
}

func (p *pruned) set(block uint64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.until) {
		block = max(block, p.block)
	}
	p.block, p.until = block, now.Add(prunedFor)
}

// anySource gets one piece of evidence that f verifies by itself, so it does
// not matter who serves it. The source that last had this kind of evidence
// goes first, then s, then the others; each gets a short head start.
func anySource[T any](ctx context.Context, e *Engine, s *source, good *atomic.Pointer[source], f func(context.Context, *source) (T, error)) (T, error) {
	order := make([]*source, 0, len(e.exec)+2)
	for _, o := range append([]*source{good.Load(), s}, e.exec...) {
		if o != nil && !slices.Contains(order, o) {
			order = append(order, o)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		v    T
		err  error
		from *source
	}
	out := make(chan answer, len(order))
	var errs []error
	started := 0
	next := func() {
		if started < len(order) {
			o := order[started]
			started++
			go func() { v, err := f(ctx, o); out <- answer{v, err, o} }()
		}
	}
	next()
	hedge := time.NewTicker(hedgeAfter)
	defer hedge.Stop()
	for len(errs) < len(order) {
		select {
		case a := <-out:
			if a.err == nil {
				good.Store(a.from)
				return a.v, nil
			}
			errs = append(errs, a.err)
			next()
		case <-hedge.C:
			next()
		case <-ctx.Done():
			var none T
			return none, ctx.Err()
		}
	}
	var none T
	for _, err := range errs {
		if errors.Is(err, errUnavailable) {
			return none, err // worth another try
		}
	}
	return none, errs[0]
}

func (e *Engine) header(ctx context.Context, s *source, hash eth.Hash) (*eth.Header, error) {
	return anySource(ctx, e, s, &e.goodHeader, func(ctx context.Context, s *source) (*eth.Header, error) { return e.headerByHash(ctx, s, hash) })
}

func (e *Engine) history(ctx context.Context, s *source, a *eth.Header, n uint64) (eth.Hash, error) {
	return anySource(ctx, e, s, &e.goodProof, func(ctx context.Context, s *source) (eth.Hash, error) { return e.historyProof(ctx, s, a, n) })
}

// historyProof proves the hash of block n from the state of anchor a.
func (e *Engine) historyProof(ctx context.Context, s *source, a *eth.Header, n uint64) (eth.Hash, error) {
	var slot eth.Hash
	for i, v := 0, n%historyWindow; v > 0; i, v = i+1, v>>8 {
		slot[31-i] = byte(v)
	}
	var p struct {
		AccountProof []eth.Bytes `json:"accountProof"`
		StorageProof []struct {
			Proof []eth.Bytes `json:"proof"`
		} `json:"storageProof"`
	}
	if err := s.call(ctx, &p, "eth_getProof", historyContract, []any{slot}, hexUint(uint64(a.Number))); err != nil {
		return eth.Hash{}, err
	}
	if len(p.StorageProof) != 1 {
		return eth.Hash{}, errors.New("eth_getProof: malformed reply")
	}
	return eth.StorageValue(a.StateRoot, historyContract, slot, raw(p.AccountProof), raw(p.StorageProof[0].Proof))
}

func raw(in []eth.Bytes) [][]byte {
	out := make([][]byte, len(in))
	for i, b := range in {
		out[i] = b
	}
	return out
}

// run fetches headers [from, from+n), each the parent of the next. The last
// must hash to end, if given.
func (e *Engine) run(ctx context.Context, s *source, from uint64, n int, end *eth.Hash) ([]*eth.Header, error) {
	return anySource(ctx, e, s, &e.goodWalk, func(ctx context.Context, s *source) ([]*eth.Header, error) {
		hs, err := s.headers(ctx, from, n)
		if err == nil && end != nil {
			err = hs[n-1].Check(*end)
		}
		for j := n - 2; err == nil && j >= 0; j-- {
			err = hs[j].Check(hs[j+1].ParentHash)
		}
		return hs, err
	})
}

// walkBack follows parent hashes from a down to block n < a.
func (e *Engine) walkBack(ctx context.Context, s *source, a anchor, n uint64, record bool) (*eth.Header, error) {
	top := uint64(a.header.Number)
	batches := int((top - n + batchSize - 1) / batchSize)
	got := make([][]*eth.Header, batches)
	errs := make([]error, batches)
	var wg sync.WaitGroup
	for i := range batches {
		from := n + uint64(i)*batchSize
		wg.Go(func() {
			got[i], errs[i] = e.run(ctx, s, from, int(min(batchSize, top-from)), nil)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	low, hash := a.header, eth.Hash{}
	for i := batches - 1; i >= 0; i-- {
		if end := got[i][len(got[i])-1]; end.Check(low.ParentHash) != nil { // a run of another chain: ask again, now knowing its end
			hs, err := e.run(ctx, s, uint64(low.Number)-uint64(len(got[i])), len(got[i]), &low.ParentHash)
			if err != nil {
				return nil, fmt.Errorf("parent walk: %w", err)
			}
			got[i] = hs
		}
		for j := len(got[i]) - 1; j >= 0; j-- {
			hash = low.ParentHash
			if err := got[i][j].Check(hash); err != nil {
				return nil, fmt.Errorf("parent walk: %w", err)
			}
			low = got[i][j]
			if record {
				if err := e.addProven(low, hash, a.final, i == 0 && j == 0); err != nil {
					return nil, err
				}
			}
		}
	}
	return low, nil
}
