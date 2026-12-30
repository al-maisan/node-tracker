package l2

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// Transaction types that only layer-2 networks have. Field order is from
// ethereum-optimism/specs (deposits.md, lagoon/post-exec.md) and
// OffchainLabs/go-ethereum (core/types/arb_types.go).
const (
	opDeposit    = 0x7e
	opPostExec   = 0x7d // from Lagoon on; refunds gas, so gas used is the sequencer's choice
	arbDeposit   = 0x64
	arbUnsigned  = 0x65
	arbContract  = 0x66
	arbRetry     = 0x68
	arbSubmit    = 0x69
	arbInternal  = 0x6a
	gasNotProven = 0 // never equals the price of a plain transfer
)

type tx struct {
	eth.Tx
	From *eth.Address `json:"from"` // covered by the hash only for types without a signature

	SourceHash *eth.Hash `json:"sourceHash"`
	Mint       *eth.Big  `json:"mint"`
	IsSystem   bool      `json:"isSystemTx"`

	RequestID     *eth.Hash    `json:"requestId"`
	TicketID      *eth.Hash    `json:"ticketId"`
	RefundTo      *eth.Address `json:"refundTo"`
	MaxRefund     *eth.Big     `json:"maxRefund"`
	FeeRefund     *eth.Big     `json:"submissionFeeRefund"`
	L1BaseFee     *eth.Big     `json:"l1BaseFee"`
	DepositValue  *eth.Big     `json:"depositValue"`
	RetryTo       *eth.Address `json:"retryTo"`
	RetryValue    *eth.Big     `json:"retryValue"`
	RetryData     eth.Bytes    `json:"retryData"`
	Beneficiary   *eth.Address `json:"beneficiary"`
	MaxSubmission *eth.Big     `json:"maxSubmissionFee"`
}

var errField = errors.New("transaction lacks a field of its type")

// list encodes fields in order; a missing one is an error, except that a nil
// recipient stands for contract creation.
func list(fields ...any) ([]byte, error) {
	var b []byte
	big := func(v *big.Int) { b = putBytes(b, v.Bytes()) }
	for _, f := range fields {
		switch v := f.(type) {
		case *eth.Hash:
			if v == nil {
				return nil, errField
			}
			b = putBytes(b, v[:])
		case *eth.Address:
			if v == nil {
				return nil, errField
			}
			b = putBytes(b, v[:])
		case recipient:
			if v.Address == nil {
				b = append(b, 0x80)
			} else {
				b = putBytes(b, v.Address[:])
			}
		case *eth.Big:
			if v == nil {
				return nil, errField
			}
			big(&v.Int)
		case eth.Uint:
			b = putUint(b, uint64(v))
		case eth.Bytes:
			b = putBytes(b, v)
		case bool:
			n := uint64(0)
			if v {
				n = 1
			}
			b = putUint(b, n)
		default:
			return nil, errField
		}
	}
	return putList(b), nil
}

type recipient struct{ *eth.Address }

// seal computes the consensus encoding and the hash. Whether the fields are
// true shows when the transactions trie is rebuilt.
func (t *tx) seal(k kind) error {
	var b []byte
	var err error
	typ := uint64(t.Type)
	switch {
	case typ == opDeposit && k != arbitrum:
		mint := t.Mint
		if mint == nil {
			mint = new(eth.Big)
		}
		b, err = list(t.SourceHash, t.From, recipient{t.To}, mint, &t.Value, t.Gas, t.IsSystem, t.Input)
	case typ == arbDeposit && k == arbitrum:
		b, err = list(t.ChainID, t.RequestID, t.From, t.To, &t.Value)
	case typ == arbUnsigned && k == arbitrum:
		b, err = list(t.ChainID, t.From, t.Nonce, t.FeeCap, t.Gas, recipient{t.To}, &t.Value, t.Input)
	case typ == arbContract && k == arbitrum:
		b, err = list(t.ChainID, t.RequestID, t.From, t.FeeCap, t.Gas, recipient{t.To}, &t.Value, t.Input)
	case typ == arbRetry && k == arbitrum:
		b, err = list(t.ChainID, t.Nonce, t.From, t.FeeCap, t.Gas, recipient{t.To}, &t.Value, t.Input, t.TicketID, t.RefundTo, t.MaxRefund, t.FeeRefund)
	case typ == arbSubmit && k == arbitrum:
		b, err = list(t.ChainID, t.RequestID, t.From, t.L1BaseFee, t.DepositValue, t.FeeCap, t.Gas, recipient{t.RetryTo}, t.RetryValue, t.Beneficiary, t.MaxSubmission, t.RefundTo, t.RetryData)
	case typ == arbInternal && k == arbitrum:
		b, err = list(t.ChainID, t.Input)
	default:
		return t.Seal() // the types that Ethereum has too
	}
	if err != nil {
		return err
	}
	t.Raw = append([]byte{byte(typ)}, b...)
	t.ID, t.Opaque = eth.Keccak(t.Raw), true // it has no signature to recover
	return nil
}

// known reports whether this version knows what a transaction of type t does.
func (k kind) known(t uint64) bool {
	if t <= 4 {
		return true
	}
	if k == arbitrum {
		return t >= arbDeposit && t <= arbInternal && t != 0x67
	}
	return t == opDeposit
}

type receipt struct {
	eth.Receipt
	DepositNonce   *eth.Uint `json:"depositNonce"`
	DepositVersion *eth.Uint `json:"depositReceiptVersion"`
}

func (r *receipt) encode() ([]byte, error) {
	if r.Status == nil || *r.Status > 1 || r.Type > 0x7f || len(r.Bloom) != 256 {
		return nil, errors.New("malformed receipt")
	}
	b := putBytes(putUint(putUint(nil, uint64(*r.Status)), uint64(r.CumulativeGas)), r.Bloom)
	var logs []byte
	for _, l := range r.Logs {
		var ts []byte
		for _, t := range l.Topics {
			ts = putBytes(ts, t[:])
		}
		logs = append(logs, putList(putBytes(append(putBytes(nil, l.Address[:]), putList(ts)...), l.Data))...)
	}
	b = append(b, putList(logs)...)
	// Since Canyon the hash covers both fields; before it, neither.
	if r.Type == opDeposit && r.DepositVersion != nil {
		if r.DepositNonce == nil {
			return nil, errors.New("malformed deposit receipt")
		}
		b = putUint(putUint(b, uint64(*r.DepositNonce)), uint64(*r.DepositVersion))
	}
	b = putList(b)
	if r.Type != 0 {
		b = append([]byte{byte(r.Type)}, b...)
	}
	return b, nil
}

// block is a layer-2 block whose content matches its own hash.
type block struct {
	eth.Block
	txs []*tx
}

func (n *Network) receipts(ctx context.Context, s *engine.Source, hash eth.Hash, h *eth.Header) ([]*eth.Receipt, error) {
	var rs []*receipt
	if err := s.Call(ctx, &rs, "eth_getBlockReceipts", hash); err != nil {
		if err2 := s.Call(ctx, &rs, "eth_getBlockReceipts", quantity(uint64(h.Number))); err2 != nil {
			return nil, err
		}
	}
	enc, out := make([][]byte, len(rs)), make([]*eth.Receipt, len(rs))
	for i, r := range rs {
		if r == nil {
			return nil, errors.New("eth_getBlockReceipts: empty entry")
		}
		b, err := r.encode()
		if err != nil {
			return nil, fmt.Errorf("receipt %d: %w", i, err)
		}
		enc[i], out[i] = b, &r.Receipt
	}
	if eth.ListRoot(enc) != h.ReceiptsRoot {
		return nil, errors.New("receipts do not match the header's receipts root")
	}
	return out, nil
}

// fetchBlock gets a whole block and rebuilds its hash and both tries.
func (n *Network) fetchBlock(ctx context.Context, s *engine.Source, hash eth.Hash) (*block, error) {
	var b struct {
		eth.Header
		Txs []*tx `json:"transactions"`
	}
	if err := s.Call(ctx, &b, "eth_getBlockByHash", hash, true); err != nil {
		return nil, err
	}
	if err := b.Header.Check(hash); err != nil {
		return nil, err
	}
	out := &block{Block: eth.Block{Header: &b.Header}, txs: b.Txs}
	enc := make([][]byte, len(b.Txs))
	refunds := false
	for i, t := range b.Txs {
		if t == nil {
			return nil, errors.New("eth_getBlockByHash: empty transaction")
		}
		err := t.seal(n.kind)
		if errors.Is(err, eth.ErrTxType) {
			var raw eth.Bytes
			if err = s.Call(ctx, &raw, "eth_getRawTransactionByHash", t.ClaimedID); err == nil {
				t.SealRaw(raw)
			}
		}
		if err != nil {
			return nil, err
		}
		refunds = refunds || t.Type == opPostExec
		enc[i] = t.Raw
		out.Txs = append(out.Txs, &t.Tx)
	}
	if eth.ListRoot(enc) != b.TxRoot {
		return nil, errors.New("transactions do not match the header's transactions root")
	}
	rs, err := engine.Fetch(ctx, n.l2, &n.goodReceipts, func(ctx context.Context, s *engine.Source) ([]*eth.Receipt, error) {
		return n.receipts(ctx, s, hash, &b.Header)
	})
	if err != nil {
		return nil, err
	}
	if len(rs) != len(b.Txs) {
		return nil, fmt.Errorf("%d transactions but %d receipts", len(b.Txs), len(rs))
	}
	gas, logs := uint64(0), 0
	for i, r := range rs {
		if uint64(r.CumulativeGas) < gas || r.Type != b.Txs[i].Type {
			return nil, fmt.Errorf("receipt %d does not fit its transaction", i)
		}
		r.GasUsed, gas = uint64(r.CumulativeGas)-gas, uint64(r.CumulativeGas)
		if refunds {
			r.GasUsed = gasNotProven
		}
		r.FirstLog, logs = logs, logs+len(r.Logs)
	}
	out.Receipts = rs
	return out, nil
}

// judge is the engine's judge, plus ETH that a deposit transaction moves: it
// has no signature, but the block's hash covers its sender.
func (n *Network) judge(c *engine.Claim, b *block, i int) (engine.Verdict, string, string) {
	t, r := b.txs[i], b.Receipts[i]
	if !n.kind.known(uint64(t.Type)) {
		return engine.CannotTell, fmt.Sprintf("transaction type %d is not supported", t.Type), ""
	}
	if (t.Type == arbSubmit || t.Type == arbRetry) && n.kind == arbitrum && *r.Status == 0 && c.Asset == "ETH" {
		return engine.CannotTell, "the transaction failed, but fees that came with it may have been refunded", ""
	}
	if minted := t.Type == opDeposit && t.Mint != nil && t.Mint.Sign() > 0; minted && *r.Status == 0 && *t.From == c.To {
		return engine.CannotTell, "the transaction failed, but ETH that came with it from Ethereum may have stayed with its sender", ""
	}
	deposit := t.Type == opDeposit && n.kind != arbitrum || t.Type == arbDeposit && n.kind == arbitrum
	if deposit && *r.Status == 1 && t.To != nil && c.Matches(*t.From, *t.To, &t.Value) {
		return engine.Proven, "", fmt.Sprintf("%d:%s:eth", c.ChainID, t.ID)
	}
	return engine.Judge(c, &b.Block, i)
}
