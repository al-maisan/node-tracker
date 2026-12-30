package l2

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// Status says pay, hold or stop for the network, given Ethereum's own status.
// Pay means that claims which are old enough can be proven: the contracts are
// the known ones, not paused, and still accept new blocks.
func (n *Network) Status(ctx context.Context, l1 engine.Status) engine.Status {
	return n.status(ctx, l1, n.lately)
}

// status asks whether a block like old(finalized L1 header) is accepted.
func (n *Network) status(ctx context.Context, l1 engine.Status, old func(*eth.Header) *eth.Header) (st engine.Status) {
	ctx, cancel := context.WithTimeout(ctx, claimLimit)
	defer cancel()
	st = engine.Status{Network: n.name, Action: engine.Hold, FinalityAge: l1.FinalityAge, Finality: l1.Finality}
	defer func() { st.Problems = n.l2.Problems() }()
	if l1.Action != engine.Pay {
		st.Action, st.Reason = l1.Action, "Ethereum: "+l1.Reason
		return st
	}
	v, err := n.view(ctx)
	if err != nil {
		if errors.Is(err, errChanged) || errors.Is(err, errPaused) {
			st.Action = engine.Stop // a person has to look
		}
		st.Reason = "the state of its contracts on Ethereum: " + err.Error()
		return st
	}
	r, err := n.accepted(ctx, v, old(v.header))
	if pending := (errPending{}); errors.As(err, &pending) {
		st.Reason = "its contracts on Ethereum have not accepted a new block for longer than normal: " + pending.why
		return st
	}
	if err == nil {
		_, err = n.headerByHash(ctx, r.header.ComputeHash()) // r may be from an earlier look
	}
	if err != nil {
		st.Reason = "no recently accepted block could be proven: " + err.Error()
		return st
	}
	st.Action = engine.Pay
	st.Reason = fmt.Sprintf("its contracts on Ethereum are the known ones, not paused, and accept new blocks (%s)", r.how)
	return st
}

// lately stands for a block so old that a working network has accepted it.
func (n *Network) lately(l1 *eth.Header) *eth.Header {
	h := &eth.Header{Time: l1.Time - min(l1.Time, eth.Uint(n.normal/time.Second))}
	if n.kind == arbitrum {
		seen := n.confirmBlocks + uint64(n.normal/(12*time.Second))
		binary.BigEndian.PutUint64(h.MixHash[8:16], uint64(l1.Number)-min(uint64(l1.Number), seen))
	}
	return h
}
