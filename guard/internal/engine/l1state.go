package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// This file is all that the layer-2 package needs from the engine: the newest
// finalized L1 header, evidence from many sources, and ancestors of a header
// whose hash the caller has proven.

// Source is one untrusted endpoint.
type Source = source

// Preferred remembers the source that last served a kind of evidence.
type Preferred = atomic.Pointer[source]

// ErrUnavailable marks trouble in reaching a source; only this is worth
// another try. ErrNull means that the source does not have the thing.
var ErrUnavailable, ErrNull = errUnavailable, errNull

func (s *source) Name() string { return s.name }

func (s *source) Call(ctx context.Context, out any, method string, params ...any) error {
	return s.call(ctx, out, method, params...)
}

// Fetch gets one piece of evidence that f verifies by itself (see anySource).
func Fetch[T any](ctx context.Context, e *Engine, good *Preferred, f func(context.Context, *Source) (T, error)) (T, error) {
	return anySource(ctx, e, e.exec[0], good, f)
}

// Sources are all execution sources.
func (e *Engine) Sources() []*Source { return slices.Clone(e.exec) }

// NewReader is an engine without finality of its own, for another chain.
func NewReader(n *beacon.Network, exec []string, hc *http.Client, now func() time.Time, log func(source, problem string)) (*Engine, error) {
	if len(exec) == 0 {
		return nil, errors.New("at least one endpoint is required")
	}
	return New(Config{Network: n, Checkpoint: beacon.Root{1}, Exec: exec, Beacon: exec[:1], Client: hc, Now: now, Log: log})
}

func (e *Engine) Note(s *Source, err error) { e.note(s, err) }

// Problems are the latest ones, by source.
func (e *Engine) Problems() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.problems)
}

// Final is the newest finalized L1 header, linked to earlier ones.
func (e *Engine) Final(ctx context.Context) (*eth.Header, beacon.Finality, error) {
	err := e.syncFinality(ctx)
	f, ok := e.store.Latest()
	if err != nil && (!ok || errors.Is(err, beacon.ErrConflict)) {
		return nil, f, err
	}
	h, err := e.header(ctx, e.exec[0], f.ExecHash)
	if err != nil {
		return nil, f, fmt.Errorf("finalized header: %w", err)
	}
	if l, err := e.canonical(ctx, e.exec[0], h); err != nil || l.hash != f.ExecHash {
		return nil, f, fmt.Errorf("the finalized header could not be linked: %w", errors.Join(err, e.store.Conflict()))
	}
	return h, f, e.store.Conflict()
}

// Trust says what a verdict at this finality rests on.
func (e *Engine) Trust(f beacon.Finality) string { return e.trust(f) }

// ChainID is the chain whose finality the engine follows.
func (e *Engine) ChainID() uint64 { return e.net.ChainID }

// Judge compares a claim with transaction i of a checked block.
func Judge(c *Claim, b *eth.Block, i int) (v Verdict, reason, id string) {
	if c.amount == nil {
		return CannotTell, "the claim was not validated", ""
	}
	return judge(c, b, i)
}

// Matches reports whether a proven ETH movement is the claimed one.
func (c *Claim) Matches(from, to eth.Address, wei *eth.Big) bool {
	return c.token == nil && c.amount != nil && to == c.To && wei.Cmp(c.amount) == 0 && (c.From == nil || *c.From == from)
}

// Under is an engine with the same sources whose chain ends in h. The caller
// has proven the hash of h.
func (e *Engine) Under(h *eth.Header) (*Engine, error) {
	u := &Engine{net: e.net, store: beacon.NewStore(e.net, e.now), exec: slices.Clone(e.exec), now: e.now, log: e.log, chain: newChain(), problems: map[string]string{}}
	return u, u.addProven(h, h.ComputeHash(), beacon.Finality{}, true)
}

// Ancestor proves the hash of block n at or below the header given to Under.
// old proves the hash of an ancestor from the state of top, at most window
// blocks down. Where that fails, parents are followed for up to maxWalk blocks.
func (e *Engine) Ancestor(ctx context.Context, n, window, maxWalk uint64, old func(ctx context.Context, top *eth.Header, n uint64) (eth.Hash, error)) (eth.Hash, error) {
	var why error
	for range maxAnchorHops {
		if l, ok := e.chain.link(n); ok {
			return l.hash, nil
		}
		a, ok := e.chain.above(n)
		if !ok {
			return eth.Hash{}, errAboveFinal
		}
		top := uint64(a.header.Number)
		if top-n > shortWalk && why == nil {
			t := max(n, top-min(top, window))
			hash, err := old(ctx, a.header, t)
			if err == nil && t == n {
				return hash, nil
			}
			if err == nil {
				var h *eth.Header
				if h, err = e.header(ctx, e.exec[0], hash); err == nil && uint64(h.Number) != t {
					err = fmt.Errorf("the history contract names block %d as %d", h.Number, t)
				}
				if err == nil {
					if err := e.addProven(h, hash, a.final, true); err != nil {
						return eth.Hash{}, err
					}
					continue
				}
			}
			why = err
		}
		if ctx.Err() != nil {
			return eth.Hash{}, ctx.Err()
		}
		if top-n > maxWalk {
			return eth.Hash{}, fmt.Errorf("the accepted block is %d blocks later and no source has the state proof that would link them: %w", top-n, why)
		}
		if _, err := e.walkBack(ctx, e.exec[0], a, max(n, top-min(top, 8*batchSize)), true); err != nil {
			return eth.Hash{}, err
		}
	}
	return eth.Hash{}, errors.New("block is too far from an accepted one")
}
