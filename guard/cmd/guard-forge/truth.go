package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The ground truth is read straight from the recorded JSON: the node's own
// from, contractAddress, gasUsed and logIndex. It shares no code with the judge.

type rpcLog struct {
	Address  string   `json:"address"`
	Topics   []string `json:"topics"`
	Data     string   `json:"data"`
	LogIndex string   `json:"logIndex"`
}

type rpcReceipt struct {
	Type       string   `json:"type"`
	Status     string   `json:"status"`
	Cumulative string   `json:"cumulativeGasUsed"`
	GasUsed    string   `json:"gasUsed"`
	Bloom      string   `json:"logsBloom"`
	Contract   *string  `json:"contractAddress"`
	Logs       []rpcLog `json:"logs"`
}

type rpcTx struct {
	Hash  string  `json:"hash"`
	Type  string  `json:"type"`
	From  string  `json:"from"`
	To    *string `json:"to"`
	Value string  `json:"value"`
	Input string  `json:"input"`
}

type rpcBlock struct {
	header   map[string]json.RawMessage
	hash     string
	number   uint64
	txs      []rpcTx
	txJSON   []json.RawMessage
	receipts []rpcReceipt
	blockRaw []byte // whole replies, as recorded
	rcptRaw  []byte
}

// payment is something that really happened, or a tempting thing that did not.
type payment struct {
	asset, tx, from, to string
	amount              string
	log                 int64 // block-wide; -1 for ETH
}

const transferSig = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

func num(s string) *big.Int {
	v, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
	if !ok {
		return new(big.Int)
	}
	return v
}

func word(s string) (addr string, clean bool) {
	if len(s) != 66 {
		return "0x" + strings.Repeat("0", 40), false
	}
	return "0x" + s[26:], strings.Trim(s[2:26], "0") == ""
}

func parseBlock(block, receipts []byte) (*rpcBlock, error) {
	var b struct{ Result map[string]json.RawMessage }
	var r struct{ Result []rpcReceipt }
	if err := json.Unmarshal(block, &b); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(receipts, &r); err != nil {
		return nil, err
	}
	out := &rpcBlock{header: b.Result, receipts: r.Result, blockRaw: block, rcptRaw: receipts}
	if err := json.Unmarshal(b.Result["transactions"], &out.txJSON); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b.Result["transactions"], &out.txs); err != nil {
		return nil, err
	}
	delete(b.Result, "transactions")
	var n string
	if json.Unmarshal(b.Result["hash"], &out.hash) != nil || json.Unmarshal(b.Result["number"], &n) != nil || len(out.txs) != len(out.receipts) {
		return nil, fmt.Errorf("incomplete block %s", out.hash)
	}
	out.number = num(n).Uint64()
	return out, nil
}

func readRaw(dir string) ([]*rpcBlock, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.block.json.gz"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []*rpcBlock
	for _, f := range files {
		a, err := gunzip(f)
		if err != nil {
			return nil, err
		}
		r, err := gunzip(strings.TrimSuffix(f, "block.json.gz") + "receipts.json.gz")
		if err != nil {
			return nil, err
		}
		b, err := parseBlock(a, r)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, b)
	}
	return out, nil
}

func gunzip(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	var v json.RawMessage
	err = json.NewDecoder(z).Decode(&v)
	return v, err
}

// payments lists what the block really paid, and ghosts: failed transactions,
// NFTs, approvals and other logs read as if they were payments.
func (b *rpcBlock) payments() (real, ghosts []payment) {
	var first int64
	for i, t := range b.txs {
		r := b.receipts[i]
		ok := r.Status == "0x1"
		if v := num(t.Value); v.Sign() > 0 {
			p := payment{asset: "ETH", tx: t.Hash, from: t.From, amount: v.String(), log: -1}
			if t.To != nil {
				p.to = *t.To
			} else if r.Contract != nil {
				p.to = *r.Contract
			}
			if ok && p.to != "" {
				real = append(real, p)
			} else if p.to != "" {
				ghosts = append(ghosts, p)
			}
		}
		for j, l := range r.Logs {
			p := payment{asset: l.Address, tx: t.Hash, log: first + int64(j)}
			var c1, c2 bool
			switch {
			case len(l.Topics) >= 3:
				p.from, c1 = word(l.Topics[1])
				p.to, c2 = word(l.Topics[2])
				if len(l.Topics) == 4 {
					p.amount = num(l.Topics[3]).String()
				} else if len(l.Data) >= 66 {
					p.amount = num(l.Data[:66]).String()
				}
			case len(l.Topics) == 2 && len(l.Data) >= 66: // such as WETH Deposit
				p.to, _ = word(l.Topics[1])
				p.from = p.to
				p.amount = num(l.Data[:66]).String()
			}
			if p.amount == "" || p.amount == "0" {
				continue
			}
			if ok && c1 && c2 && l.Topics[0] == transferSig && len(l.Topics) == 3 && len(l.Data) == 66 {
				real = append(real, p)
			} else {
				ghosts = append(ghosts, p)
			}
		}
		first += int64(len(r.Logs))
	}
	return real, ghosts
}

// truth answers whether a claim states a real payment exactly.
type truth struct {
	pays  map[string]payment // by asset kind, transaction and log
	loose map[string]bool    // transactions whose code may have moved ETH unseen
	reuse bool               // the block reuses transactions of others: do not compare payment ids
}

func (t *truth) loner() *truth { t.reuse = true; return t }

func slot(tx string, log int64) string { return fmt.Sprintf("%s/%d", tx, log) }

func newTruth(blocks ...*rpcBlock) *truth {
	t := &truth{pays: map[string]payment{}, loose: map[string]bool{}}
	for _, b := range blocks {
		ps, _ := b.payments()
		for _, p := range ps {
			t.pays[slot(p.tx, p.log)] = p
		}
		for i, x := range b.txs {
			r := b.receipts[i]
			t.loose[x.Hash] = r.Status == "0x1" && (x.To == nil || x.Input != "0x" || num(r.GasUsed).Uint64() != 21000)
		}
	}
	return t
}

// holds reports whether c is exactly a real payment, and which.
func (t *truth) holds(c *claim) (string, bool) {
	if c.bad || c.Chain != 1 {
		return "", false
	}
	log := int64(-1)
	if c.Asset != "ETH" {
		if c.Log == nil {
			return "", false
		}
		log = int64(*c.Log)
	} else if c.Log != nil {
		return "", false
	}
	k := slot(c.Tx, log)
	p, ok := t.pays[k]
	return k, ok && p.asset == c.Asset && p.to == c.To && p.amount == c.Amount && (c.From == "" || c.From == p.from)
}
