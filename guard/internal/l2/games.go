package l2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const (
	pivots      = 16  // list entries read in one proof
	maxGames    = 256 // looked at for one claim
	morePending = 3   // undecided games to look past: a later one may be done first
	moreChanged = 8   // the same for games of an unknown implementation
	defenderWon = 2
)

// entry is a GameId of the factory: type (4 bytes), creation time (8), address (20).
type entry eth.Hash

func (e entry) kind() uint32         { return binary.BigEndian.Uint32(e[:4]) }
func (e entry) created() uint64      { return binary.BigEndian.Uint64(e[4:12]) }
func (e entry) address() eth.Address { return eth.Address(e[12:]) }

// entries proves the factory's list entries [from, from+step, ..), below to.
func (n *Network) entries(ctx context.Context, v *view, from, to, step uint64) error {
	base := eth.Keccak(func() []byte { s := word(slotGameList); return s[:] }())
	var idx []uint64
	var slots []eth.Hash
	v.mu.Lock()
	for i := from; i < to; i += step {
		if _, ok := v.list[i]; !ok {
			idx, slots = append(idx, i), append(slots, plus(base, i))
		}
	}
	v.mu.Unlock()
	if len(idx) == 0 {
		return nil
	}
	a, err := prove(ctx, n.l1, &n.goodL1, v.header, n.factory, slots...)
	if err != nil {
		return fmt.Errorf("list of games: %w", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for k, i := range idx {
		if a.slots[k] == (eth.Hash{}) {
			return errors.New("list of games: an entry is empty")
		}
		v.list[i] = entry(a.slots[k])
	}
	return nil
}

func (v *view) entry(i uint64) entry {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.list[i]
}

// firstSince is the index of the first game created at t or later.
func (n *Network) firstSince(ctx context.Context, v *view, t, count uint64) (uint64, error) {
	lo, hi := uint64(0), count
	for lo < hi {
		step := (hi-lo)/pivots + 1
		if err := n.entries(ctx, v, lo, hi, step); err != nil {
			return 0, err
		}
		nlo, nhi := lo, hi
		for i := lo; i < hi; i += step {
			if v.entry(i).created() >= t {
				nhi = i
				break
			}
			nlo = i + 1
		}
		lo, hi = nlo, nhi
	}
	return lo, nil
}

// resolved finds a dispute game that covers h and that the registry's own
// rule (isGameClaimValid) accepts at the time of the finalized L1 block.
func (n *Network) resolved(ctx context.Context, v *view, h *eth.Header) (*root, error) {
	reg := v.words[n.registry][word(slotRespected)]
	retired := number(reg[20:28])
	count := number32(v.words[n.factory][word(slotGameList)])
	i, err := n.firstSince(ctx, v, max(uint64(h.Time), retired+1, n.since), count)
	if err != nil {
		return nil, err
	}
	pending, seen := error(errPending{"no proposal on Ethereum covers it yet"}), 0
	bad, changed := error(nil), 0
	for looked := 0; i < count; i++ {
		if looked++; looked > maxGames {
			return nil, fmt.Errorf("none of %d dispute games that could cover the block is accepted: %w", maxGames, cmpErr(bad, pending))
		}
		if err := n.entries(ctx, v, i, min(i+pivots, count), 1); err != nil {
			return nil, err
		}
		e := v.entry(i)
		if e.kind() != n.gameType {
			continue
		}
		g, err := v.games.do(ctx, e.address(), func(ctx context.Context) (*game, error) { return n.game(ctx, v, e) })
		if err != nil {
			return nil, fmt.Errorf("dispute game %s: %w", e.address(), err)
		}
		if g.changed != nil {
			if changed++; changed > moreChanged {
				break
			}
			bad = fmt.Errorf("dispute game %s: %w", e.address(), g.changed)
			continue
		}
		if !g.covers(h) {
			i += g.behind(uint64(h.Number))
			continue
		}
		if g.rejected != "" {
			continue
		}
		if g.pending != "" {
			if seen++; seen == 1 {
				pending = errPending{fmt.Sprintf("dispute game %s for it %s", e.address(), g.pending)}
			}
			if seen > morePending {
				break
			}
			continue
		}
		num, output := g.nearest(uint64(h.Number))
		r, err := n.roots.do(ctx, output, func(ctx context.Context) (*root, error) { return n.outputRoot(ctx, g, num, output, e.address()) })
		if err != nil {
			return nil, fmt.Errorf("block of dispute game %s: %w", e.address(), err)
		}
		if r.header.Number < h.Number {
			return nil, errors.New("the accepted block is older than its time says")
		}
		return r, nil
	}
	if bad != nil && seen == 0 {
		return nil, bad
	}
	return nil, pending
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// game is one dispute game as proven at one L1 block.
type game struct {
	changed           error  // it is not a kind of game that this version knows
	rejected, pending string // why it is not accepted (for good, or so far)

	number, time uint64 // of the layer-2 block; one of them is known
	output       eth.Hash
	start        uint64     // aggregate games: the block that the proof starts from
	between      []eth.Hash // and its output roots at equal steps up to number
}

// nearest is the lowest output root of the game at or after block num. Base's
// proofs cover the intermediate roots like the last one (_verifyProof), and a
// wrong one loses the game.
func (g *game) nearest(num uint64) (uint64, eth.Hash) {
	count := uint64(len(g.between))
	if count == 0 || g.start >= g.number || (g.number-g.start)%count != 0 {
		return g.number, g.output
	}
	step, k := (g.number-g.start)/count, uint64(0)
	if num > g.start {
		k = (num - g.start - 1) / step
	}
	return g.start + (k+1)*step, g.between[k]
}

func (g *game) covers(h *eth.Header) bool {
	return g.time >= uint64(h.Time) && g.time != 0 || g.number >= uint64(h.Number) && g.number != 0
}

// behind says how many games after this one cannot reach block num either: each
// aggregate game goes one step further than the one it builds on.
func (g *game) behind(num uint64) uint64 {
	if g.start == 0 || g.start >= g.number || num <= g.number {
		return 0
	}
	return (num - g.number - 1) / (g.number - g.start)
}

// clone is the code that the factory deploys for a game (Solady's clone with
// immutable arguments): a proxy to impl, then the arguments and their length.
func clone(impl eth.Address, args []byte) []byte {
	ext := len(args) + 2
	b := bytes.Clone(cloneHead)
	b = append(b, byte(ext>>8), byte(ext))
	b = append(b, 0x80, 0x60, 0x62, 0x36, 0x39, 0x36, 0x01, 0x3d, 0x73)
	b = append(b, impl[:]...)
	b = append(b, 0x5a, 0xf4, 0x3d, 0x3d, 0x93, 0x80, 0x3e, 0x60, 0x60, 0x57, 0xfd, 0x5b, 0xf3)
	b = append(b, args...)
	return append(b, byte(ext>>8), byte(ext))
}

const cloneArgs = 54 + 2 + 9 + 20 + 13 // where the arguments start

// game proves the state of one game and applies the registry's rule to it.
func (n *Network) game(ctx context.Context, v *view, e entry) (*game, error) {
	addr, now := e.address(), uint64(v.header.Time)
	slots := []eth.Hash{word(0), word(slotWasRespected)}
	if n.kind == aggregate {
		slots[1] = word(slotStartBlock)
	}
	a, err := prove(ctx, n.l1, &n.goodL1, v.header, addr, slots...)
	if err != nil {
		return nil, err
	}
	code, err := n.codes.do(ctx, a.code, func(ctx context.Context) (eth.Bytes, error) {
		return engine.Fetch(ctx, n.l1, &n.goodCode, func(ctx context.Context, s *engine.Source) (b eth.Bytes, err error) {
			if err = s.Call(ctx, &b, "eth_getCode", addr, quantity(uint64(v.header.Number))); err == nil && eth.Keccak(b) != a.code {
				err = errors.New("eth_getCode: not the code of this contract")
			}
			return b, err
		})
	})
	if err != nil {
		return nil, err
	}
	// The whole code must be what the factory makes from the pinned
	// implementation, or the storage below could mean something else.
	if len(code) < cloneArgs+2 {
		return &game{changed: errChanged}, nil
	}
	args := code[cloneArgs : len(code)-2]
	if !bytes.Equal(code, clone(n.gameImpl, args)) {
		return &game{changed: fmt.Errorf("%w: another game implementation", errChanged)}, nil
	}
	g := new(game)
	claimed, extra, err := n.decode(args, g)
	if errors.Is(err, errChanged) {
		return &game{changed: err}, nil
	}
	if err != nil {
		return nil, err
	}
	s := a.slots[0] // from the right: createdAt 8, resolvedAt 8, status 1, initialized 1
	created, resolved, status, ready := number(s[24:]), number(s[16:24]), s[15], s[14] == 1
	respected := s[13] == 1
	if n.kind == superRoot {
		respected = a.slots[1] == word(1)
	}
	delay := n.delay
	if n.kind == aggregate {
		g.start = number32(a.slots[1])
	} else {
		if delay = number32(v.words[n.registry][word(slotDelay)]); delay == 0 {
			return nil, errors.New("the registry has no finality delay")
		}
	}
	switch {
	case !ready || created != e.created():
		g.rejected = "is not the game that the factory listed"
	case !respected:
		g.rejected = "was not of the respected type when it was made"
	case status == 0:
		g.pending = "is still open to challenge"
	case status != defenderWon:
		g.rejected = "was lost by its defender"
	case resolved == 0 || resolved > now || created > resolved:
		g.rejected = "has impossible times"
	case now-resolved <= delay:
		g.pending = "is resolved, but the finality delay is not over"
	}
	if g.rejected != "" || g.pending != "" {
		return g, nil
	}
	black, err := prove(ctx, n.l1, &n.goodL1, v.header, n.registry, inMap(addrWord(addr), slotBlacklist))
	if err != nil {
		return nil, fmt.Errorf("blacklist: %w", err)
	}
	if black.slots[0] != (eth.Hash{}) {
		g.rejected = "is blacklisted"
		return g, nil
	}
	listed, err := prove(ctx, n.l1, &n.goodL1, v.header, n.factory, inMap(gameUUID(n.gameType, claimed, extra), slotGames))
	if err != nil {
		return nil, fmt.Errorf("factory: %w", err)
	}
	if entry(listed.slots[0]) != e {
		g.rejected = "is not registered in the factory for its own root"
	}
	return g, nil
}

// gameUUID is keccak(abi.encode(type, root, extraData)).
func gameUUID(kind uint32, claimed eth.Hash, extra []byte) eth.Hash {
	t, off, size := word(uint64(kind)), word(0x60), word(uint64(len(extra)))
	return eth.Keccak(t[:], claimed[:], off[:], size[:], extra, make([]byte, (32-len(extra)%32)%32))
}

// decode reads a game's arguments: creator (20 bytes), root (32), L1 head (32),
// then for type 9: type (4), super root preimage, configuration;
// for type 621: L2 block number (32), parent game (20), intermediate roots.
func (n *Network) decode(args []byte, g *game) (claimed eth.Hash, extra []byte, err error) {
	bad := func(why string) (eth.Hash, []byte, error) { return claimed, nil, errors.New("game arguments: " + why) }
	if len(args) < 84+52 {
		return bad("too short")
	}
	claimed, extra = eth.Hash(args[20:52]), args[84:]
	if n.kind == aggregate {
		if len(extra) != n.extraLen {
			return bad("unexpected length")
		}
		if eth.Hash(extra[len(extra)-32:]) != claimed || slices.Max(extra[:24]) != 0 {
			return bad("the last intermediate root is not the claimed root")
		}
		g.number, g.output = number(extra[24:32]), claimed
		for r := extra[52:]; len(r) > 0; r = r[32:] {
			g.between = append(g.between, eth.Hash(r[:32]))
		}
		return claimed, extra, nil
	}
	end := len(extra) - len(n.gameArgs)
	if end < 4+9+64 || binary.BigEndian.Uint32(extra) != n.gameType {
		return bad("wrong type or too short")
	}
	if !bytes.Equal(extra[end:], n.gameArgs) {
		return claimed, nil, fmt.Errorf("%w: another game configuration", errChanged)
	}
	extra = extra[4:end]
	if g.time, g.output, err = superOutput(extra, claimed, n.chain); err != nil {
		g.rejected = err.Error()
	}
	return claimed, extra, nil
}

// superOutput finds a chain's output root in the preimage of a super root:
// version 1, a time (8 bytes), then chain id and output root for each chain.
func superOutput(super []byte, claimed eth.Hash, chain uint64) (time uint64, output eth.Hash, err error) {
	if len(super) < 9+64 || (len(super)-9)%64 != 0 || super[0] != 1 || eth.Keccak(super) != claimed {
		return 0, output, errors.New("does not hold the preimage of its super root")
	}
	found := false
	for p := super[9:]; len(p) > 0; p = p[64:] {
		if eth.Hash(p[:32]) == word(chain) {
			if found {
				return 0, output, errors.New("names the chain twice")
			}
			found, output = true, eth.Hash(p[32:64])
		}
	}
	if !found {
		return 0, output, errors.New("does not cover this chain")
	}
	return binary.BigEndian.Uint64(super[1:9]), output, nil
}

// outputRoot finds the layer-2 header that a game's output root commits to:
// keccak(version 0, state root, message passer storage root, block hash). The
// header itself holds the third since Isthmus.
func (n *Network) outputRoot(ctx context.Context, g *game, num uint64, output eth.Hash, addr eth.Address) (*root, error) {
	if n.kind == superRoot {
		num = n.genesisBlock + (g.time-n.genesisTime)/n.blockTime // only a hint: the root decides
	}
	h, err := engine.Fetch(ctx, n.l2, &n.goodHeader, func(ctx context.Context, s *engine.Source) (*eth.Header, error) {
		h := new(eth.Header)
		if err := s.Call(ctx, h, "eth_getBlockByNumber", quantity(num), false); err != nil {
			return nil, err
		}
		if h.WithdrawalsRoot == nil || outputOf(h) != output {
			return nil, fmt.Errorf("block %d does not match the accepted output root", num)
		}
		return h, nil
	})
	if err != nil {
		return nil, err
	}
	if uint64(h.Number) != num || g.time != 0 && uint64(h.Time) > g.time {
		return nil, errors.New("the accepted block has an unexpected number or time")
	}
	return newRoot(n.l2, h, fmt.Sprintf("dispute game %s, resolved for its defender, covers block %d", addr, num))
}

func outputOf(h *eth.Header) eth.Hash {
	hash, version := h.ComputeHash(), eth.Hash{}
	return eth.Keccak(version[:], h.StateRoot[:], h.WithdrawalsRoot[:], hash[:])
}
