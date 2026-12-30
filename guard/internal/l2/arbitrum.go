package l2

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const (
	logWindow  = 900 // L1 blocks in one eth_getLogs; more is refused by public nodes
	maxWindows = 80  // about 10 days
	maxMissed  = 2   // windows to pass over because sources failed
	slotRoots  = 3   // Outbox.roots: send root -> hash of the confirmed L2 block
)

var sendRootUpdated = eth.Keccak([]byte("SendRootUpdated(bytes32,bytes32)"))

// confirmed finds a block at or after h whose assertion the rollup contract
// has confirmed: only that writes its hash into the outbox. Logs say where to
// look; the outbox's storage decides.
func (n *Network) confirmed(ctx context.Context, v *view, h *eth.Header) (*root, error) {
	// The header holds the L1 block number that the block saw.
	from, last := binary.BigEndian.Uint64(h.MixHash[8:16])+n.confirmBlocks, uint64(v.header.Number)
	if from > last {
		return nil, errPending{fmt.Sprintf("the challenge period (%d Ethereum blocks) is not over", n.confirmBlocks)}
	}
	if from < n.confirmBlocks {
		return nil, errors.New("impossible L1 block number")
	}
	from -= from % logWindow // so that claims share windows; earlier blocks do no harm
	var missed error
	misses := 0
	for range maxWindows {
		if from > last {
			if missed != nil {
				break
			}
			return nil, errPending{"no confirmed assertion on Ethereum covers it yet"}
		}
		to := min(from+logWindow-1, last)
		for _, all := range []bool{false, true} {
			hashes, err := v.confirmed.do(ctx, window{from, all}, func(ctx context.Context) ([]eth.Hash, error) {
				if all {
					return n.allConfirmations(ctx, v, from, to)
				}
				return n.confirmations(ctx, v, from, to)
			})
			if err != nil && !errors.Is(err, errNone) {
				missed = err
			}
			for _, hash := range hashes {
				r, err := n.confirmedRoot(ctx, hash)
				if err != nil {
					missed = err
					continue
				}
				if r.header.Number >= h.Number {
					return r, nil
				}
			}
			if len(hashes) == 0 {
				break // that took the word of all sources already
			}
		}
		if missed != nil {
			if misses++; misses > maxMissed {
				break
			}
		}
		from = to + 1
	}
	if missed != nil {
		return nil, fmt.Errorf("confirmations on Ethereum: %w", missed)
	}
	return nil, errors.New("no confirmed assertion that covers it was found in time")
}

// window is a range of L1 blocks, by its first one.
type window struct {
	from uint64
	all  bool // with the logs of every source, not only the first good answer
}

func (n *Network) confirmedRoot(ctx context.Context, hash eth.Hash) (*root, error) {
	return n.roots.do(ctx, hash, func(ctx context.Context) (*root, error) {
		b, err := n.headerByHash(ctx, hash)
		if err != nil {
			return nil, err
		}
		return newRoot(n.l2, b, fmt.Sprintf("a confirmed assertion ends in block %d", b.Number))
	})
}

func (n *Network) headerByHash(ctx context.Context, hash eth.Hash) (*eth.Header, error) {
	return engine.Fetch(ctx, n.l2, &n.goodHeader, func(ctx context.Context, s *engine.Source) (*eth.Header, error) {
		h := new(eth.Header)
		if err := s.Call(ctx, h, "eth_getBlockByHash", hash, false); err != nil {
			return nil, err
		}
		return h, h.Check(hash)
	})
}

var errNone = errors.New("no confirmation in this range")

// confirmations lists the L2 blocks that the outbox got in some L1 blocks and
// still holds. A source that shows none is not believed until all others agree.
func (n *Network) confirmations(ctx context.Context, v *view, from, to uint64) ([]eth.Hash, error) {
	return engine.Fetch(ctx, n.l1, &n.goodLogs, func(ctx context.Context, s *engine.Source) ([]eth.Hash, error) {
		return n.confirmationsFrom(ctx, s, v, from, to)
	})
}

// allConfirmations joins what all sources show: one may show true logs but
// leave some out.
func (n *Network) allConfirmations(ctx context.Context, v *view, from, to uint64) ([]eth.Hash, error) {
	ss := n.l1.Sources()
	outs, errs := make([][]eth.Hash, len(ss)), make([]error, len(ss))
	var wg sync.WaitGroup
	for i, s := range ss {
		wg.Go(func() { outs[i], errs[i] = n.confirmationsFrom(ctx, s, v, from, to) })
	}
	wg.Wait()
	if out := slices.Concat(outs...); len(out) > 0 {
		return out, nil
	}
	return nil, errors.Join(errs...)
}

func (n *Network) confirmationsFrom(ctx context.Context, s *engine.Source, v *view, from, to uint64) ([]eth.Hash, error) {
	var logs []struct {
		Topics []eth.Hash `json:"topics"`
	}
	err := s.Call(ctx, &logs, "eth_getLogs", map[string]any{"address": n.outbox, "topics": []any{sendRootUpdated}, "fromBlock": quantity(from), "toBlock": quantity(to)})
	if err != nil {
		return nil, err
	}
	if len(logs) == 0 {
		return nil, errNone
	}
	if len(logs) > logWindow {
		return nil, errors.New("eth_getLogs: too many confirmations")
	}
	slots := make([]eth.Hash, len(logs))
	for i, l := range logs {
		if len(l.Topics) != 3 {
			return nil, errors.New("eth_getLogs: malformed reply")
		}
		slots[i] = inMap(l.Topics[1], slotRoots)
	}
	a, err := prove(ctx, n.l1, &n.goodL1, v.header, n.outbox, slots...)
	if err != nil {
		return nil, err
	}
	var out []eth.Hash
	for i, l := range logs {
		// A later assertion with the same send root replaces the block.
		if a.slots[i] == l.Topics[2] && a.slots[i] != (eth.Hash{}) {
			out = append(out, l.Topics[2])
		}
	}
	if len(out) == 0 {
		return nil, errNone
	}
	return out, nil
}
