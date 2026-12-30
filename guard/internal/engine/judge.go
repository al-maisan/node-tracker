package engine

import (
	"fmt"
	"math/big"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

type Verdict string

const (
	Proven     Verdict = "PROVEN"
	NotYet     Verdict = "NOT_YET"
	False      Verdict = "FALSE"
	CannotTell Verdict = "CANNOT_TELL"
)

// transferTopic is keccak("Transfer(address,address,uint256)").
var transferTopic = eth.Keccak([]byte("Transfer(address,address,uint256)"))

// judge compares the claim with transaction i of a block whose content is
// already checked. It says Proven, False or CannotTell; finality is the
// caller's business. id names the payment and is set only with Proven.
func judge(c *Claim, b *eth.Block, i int) (v Verdict, reason, id string) {
	tx, r := b.Txs[i], b.Receipts[i]
	if *r.Status != 1 {
		return False, "the transaction failed, so it paid nothing", ""
	}
	if c.token == nil {
		return judgeETH(c, tx, r, b.Header.SlotNumber != nil)
	}
	n := *c.LogIndex
	first := uint64(r.FirstLog)
	if n < first || n >= first+uint64(len(r.Logs)) {
		return False, fmt.Sprintf("log %d is not in this transaction", n), ""
	}
	l := r.Logs[n-first]
	switch {
	case l.Address != *c.token:
		return False, "the log was written by another contract: " + l.Address.String(), ""
	case len(l.Topics) == 0 || l.Topics[0] != transferTopic:
		return False, "the log is not a Transfer", ""
	case len(l.Topics) == 4 && len(l.Data) == 0:
		return CannotTell, "the log moves an NFT, or the token writes amounts in a non-standard form", ""
	case len(l.Topics) != 3 || len(l.Data) != 32 || !cleanAddress(l.Topics[1]) || !cleanAddress(l.Topics[2]):
		return CannotTell, "the token writes Transfer logs in a non-standard form", ""
	}
	from, to, amount := eth.Address(l.Topics[1][12:]), eth.Address(l.Topics[2][12:]), new(big.Int).SetBytes(l.Data)
	switch {
	case to != c.To:
		return False, "the transfer went to " + to.String(), ""
	case amount.Cmp(c.amount) != 0:
		return False, "the transfer moved " + amount.String(), ""
	case c.From != nil && from != *c.From:
		return False, "the transfer came from " + from.String(), ""
	}
	return Proven, "", fmt.Sprintf("%d:%s:log:%d", c.ChainID, tx.ID, n-first)
}

func judgeETH(c *Claim, tx *eth.Tx, r *eth.Receipt, amsterdam bool) (Verdict, string, string) {
	if tx.Opaque {
		return CannotTell, fmt.Sprintf("transaction type %d is not supported", tx.Type), ""
	}
	sender, err := tx.Sender()
	if err != nil {
		return CannotTell, "cannot recover the sender: " + err.Error(), ""
	}
	to := tx.Created(sender)
	if tx.To != nil {
		to = *tx.To
	}
	var why string
	switch {
	case to != c.To:
		why = "the transaction itself pays " + to.String()
	case tx.Value.Cmp(c.amount) != 0:
		why = "the transaction itself moves " + tx.Value.String() + " wei"
	case c.From != nil && sender != *c.From:
		why = "the transaction was signed by " + sender.String()
	default:
		return Proven, "", fmt.Sprintf("%d:%s:eth", c.ChainID, tx.ID)
	}
	// Code that ran may have moved ETH on its own. Before Amsterdam 21000 gas
	// means that none ran; after it the price list no longer says so (EIP-2780).
	if amsterdam || r.GasUsed != 21000 || len(tx.Input) != 0 || tx.To == nil {
		return CannotTell, why + "; a contract call may have moved more ETH, which this version cannot prove", ""
	}
	return False, why, ""
}

func cleanAddress(h eth.Hash) bool { return [12]byte(h[:12]) == [12]byte{} }
