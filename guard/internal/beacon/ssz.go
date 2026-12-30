// Package beacon is an Ethereum light client: from one trusted checkpoint it
// follows sync-committee signatures to finalized execution block hashes.
// It covers Deneb to Gloas (Glamsterdam) and does no I/O.
package beacon

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"strconv"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

type Root = eth.Hash

func hash2(a, b Root) Root {
	var buf [64]byte
	copy(buf[:], a[:])
	copy(buf[32:], b[:])
	return sha256.Sum256(buf[:])
}

// merkleize pads the leaves with zero subtrees to 2^depth.
func merkleize(leaves []Root, depth int) Root {
	var zero Root
	layer := append([]Root(nil), leaves...)
	for range depth {
		if len(layer)%2 == 1 {
			layer = append(layer, zero)
		}
		for i := 0; i < len(layer); i += 2 {
			layer[i/2] = hash2(layer[i], layer[i+1])
		}
		layer = layer[:len(layer)/2]
		zero = hash2(zero, zero)
	}
	if len(layer) == 0 {
		return zero
	}
	return layer[0]
}

func u64Leaf(v uint64) (r Root) { binary.LittleEndian.PutUint64(r[:], v); return r }

func bytesLeaves(b []byte) []Root {
	out := make([]Root, (len(b)+31)/32)
	for i := range out {
		copy(out[i][:], b[32*i:])
	}
	return out
}

// checkBranch verifies a Merkle branch. Branches may carry leading zero
// roots, which newer formats use to pad older data ("normalized").
func checkBranch(leaf Root, branch []Root, gindex uint64, root Root) error {
	depth := bits.Len64(gindex) - 1
	extra := len(branch) - depth
	if extra < 0 {
		return fmt.Errorf("branch has %d roots, want %d", len(branch), depth)
	}
	for _, r := range branch[:extra] {
		if r != (Root{}) {
			return errors.New("branch padding is not zero")
		}
	}
	for i, r := range branch[extra:] {
		if gindex>>i&1 == 1 {
			leaf = hash2(r, leaf)
		} else {
			leaf = hash2(leaf, r)
		}
	}
	if leaf != root {
		return errors.New("branch does not lead to the root")
	}
	return nil
}

// U64 is a decimal string, as the beacon API writes numbers.
type U64 uint64

func (u *U64) UnmarshalText(b []byte) error {
	v, err := strconv.ParseUint(string(b), 10, 64)
	*u = U64(v)
	return err
}

type BlockHeader struct {
	Slot          U64  `json:"slot"`
	ProposerIndex U64  `json:"proposer_index"`
	ParentRoot    Root `json:"parent_root"`
	StateRoot     Root `json:"state_root"`
	BodyRoot      Root `json:"body_root"`
}

func (h *BlockHeader) Root() Root {
	return merkleize([]Root{u64Leaf(uint64(h.Slot)), u64Leaf(uint64(h.ProposerIndex)), h.ParentRoot, h.StateRoot, h.BodyRoot}, 3)
}

// payloadHeader is the Deneb..Fulu ExecutionPayloadHeader.
type payloadHeader struct {
	ParentHash       Root        `json:"parent_hash"`
	FeeRecipient     eth.Address `json:"fee_recipient"`
	StateRoot        Root        `json:"state_root"`
	ReceiptsRoot     Root        `json:"receipts_root"`
	LogsBloom        eth.Bytes   `json:"logs_bloom"`
	PrevRandao       Root        `json:"prev_randao"`
	BlockNumber      U64         `json:"block_number"`
	GasLimit         U64         `json:"gas_limit"`
	GasUsed          U64         `json:"gas_used"`
	Timestamp        U64         `json:"timestamp"`
	ExtraData        eth.Bytes   `json:"extra_data"`
	BaseFeePerGas    dec256      `json:"base_fee_per_gas"`
	BlockHash        Root        `json:"block_hash"`
	TransactionsRoot Root        `json:"transactions_root"`
	WithdrawalsRoot  Root        `json:"withdrawals_root"`
	BlobGasUsed      U64         `json:"blob_gas_used"`
	ExcessBlobGas    U64         `json:"excess_blob_gas"`
}

func (p *payloadHeader) root() (Root, error) {
	if len(p.LogsBloom) != 256 || len(p.ExtraData) > 32 {
		return Root{}, errors.New("malformed execution header")
	}
	var fee Root
	copy(fee[:], p.FeeRecipient[:])
	extra := hash2(merkleize(bytesLeaves(p.ExtraData), 0), u64Leaf(uint64(len(p.ExtraData))))
	return merkleize([]Root{
		p.ParentHash, fee, p.StateRoot, p.ReceiptsRoot, merkleize(bytesLeaves(p.LogsBloom), 3), p.PrevRandao,
		u64Leaf(uint64(p.BlockNumber)), u64Leaf(uint64(p.GasLimit)), u64Leaf(uint64(p.GasUsed)), u64Leaf(uint64(p.Timestamp)),
		extra, Root(p.BaseFeePerGas), p.BlockHash, p.TransactionsRoot, p.WithdrawalsRoot,
		u64Leaf(uint64(p.BlobGasUsed)), u64Leaf(uint64(p.ExcessBlobGas)),
	}, 5), nil
}
