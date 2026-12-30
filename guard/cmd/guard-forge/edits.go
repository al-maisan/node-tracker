package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// draft is a block being forged, and the claim that the forgery would prove.
type draft struct {
	m    *mini
	c    *claim
	post func(block, receipts []byte) ([]byte, []byte) // edits of the reply text
}

func (d *draft) firstLog(i int) (n uint64) {
	for _, r := range d.m.rcs[:i] {
		n += uint64(len(r.Logs))
	}
	return n
}

func isTransfer(l rpcLog) bool {
	return len(l.Topics) == 3 && l.Topics[0] == transferSig && len(l.Data) == 66
}

// token picks a real token transfer and gives its transaction a private copy
// of the logs, so that edits do not reach the original.
func (d *draft) token(r *rand.Rand) (i, j int, ok bool) {
	type at struct{ i, j int }
	var all []at
	for i, rc := range d.m.rcs {
		for j, l := range rc.Logs {
			if isTransfer(l) {
				all = append(all, at{i, j})
			}
		}
	}
	if len(all) == 0 {
		return 0, 0, false
	}
	a := all[r.IntN(len(all))]
	d.own(a.i)
	return a.i, a.j, true
}

func (d *draft) own(i int) {
	ls := append([]rpcLog(nil), d.m.rcs[i].Logs...)
	for j := range ls {
		ls[j].Topics = append([]string(nil), ls[j].Topics...)
	}
	d.m.rcs[i].Logs = ls
}

func (d *draft) str(i int, k string) string {
	var s string
	_ = json.Unmarshal(d.m.txs[i][k], &s) // null and absent both give ""
	return s
}

// claimLog states what log j of receipt i now says.
func (d *draft) claimLog(i, j int) {
	l, n := d.m.rcs[i].Logs[j], d.firstLog(i)+uint64(j)
	from, _ := word(l.Topics[1])
	to, _ := word(l.Topics[2])
	d.c = &claim{Chain: 1, Asset: l.Address, Tx: d.str(i, "hash"), From: from, To: to, Amount: num(l.Data).String(), Log: &n}
}

// claimTx states what transaction i now says. Its signer is not claimed.
func (d *draft) claimTx(i int) {
	d.c = &claim{Chain: 1, Asset: "ETH", Tx: d.str(i, "hash"), To: d.str(i, "to"), Amount: num(d.str(i, "value")).String()}
}

func (d *draft) setTx(i int, k string, v json.RawMessage) {
	d.m.txs[i] = cloneMap(d.m.txs[i])
	d.m.txs[i][k] = v
}

func randAddr(r *rand.Rand) string {
	return fmt.Sprintf("0x%016x%016x%08x", r.Uint64(), r.Uint64(), r.Uint32())
}

func word32(v *big.Int) string { return fmt.Sprintf("0x%064x", v) }

type replyEdit struct {
	name string
	do   func(r *rand.Rand, d *draft) bool
}

func onLog(f func(r *rand.Rand, d *draft, i, j int)) func(*rand.Rand, *draft) bool {
	return func(r *rand.Rand, d *draft) bool {
		i, j, ok := d.token(r)
		if ok {
			f(r, d, i, j)
		}
		return ok
	}
}

func onTx(f func(r *rand.Rand, d *draft, i int)) func(*rand.Rand, *draft) bool {
	return func(r *rand.Rand, d *draft) bool {
		i := r.IntN(len(d.m.txs))
		if d.str(i, "to") == "" || num(d.str(i, "value")).Sign() == 0 {
			return false
		}
		f(r, d, i)
		return true
	}
}

// replyEdits change what the block says. Alone they leave a broken hash;
// with reseal they give a block that is consistent but not the real one.
var replyEdits = []replyEdit{
	{"log_amount", onLog(func(r *rand.Rand, d *draft, i, j int) {
		l := &d.m.rcs[i].Logs[j]
		l.Data = word32(new(big.Int).Add(num(l.Data), big.NewInt(1+r.Int64N(1<<40))))
		d.claimLog(i, j)
	})},
	{"log_to", onLog(func(r *rand.Rand, d *draft, i, j int) {
		d.m.rcs[i].Logs[j].Topics[2] = "0x" + strings.Repeat("0", 24) + randAddr(r)[2:]
		d.claimLog(i, j)
	})},
	{"log_from", onLog(func(r *rand.Rand, d *draft, i, j int) {
		d.m.rcs[i].Logs[j].Topics[1] = "0x" + strings.Repeat("0", 24) + randAddr(r)[2:]
		d.claimLog(i, j)
	})},
	{"log_token", onLog(func(r *rand.Rand, d *draft, i, j int) {
		d.m.rcs[i].Logs[j].Address = randAddr(r)
		d.claimLog(i, j)
	})},
	{"log_repeated", onLog(func(r *rand.Rand, d *draft, i, j int) {
		d.m.rcs[i].Logs = append(d.m.rcs[i].Logs, d.m.rcs[i].Logs[j])
		d.claimLog(i, len(d.m.rcs[i].Logs)-1)
	})},
	{"log_removed_before", onLog(func(r *rand.Rand, d *draft, i, j int) {
		if j > 0 {
			d.m.rcs[i].Logs = d.m.rcs[i].Logs[1:]
			d.claimLog(i, j-1)
		} else {
			d.m.rcs[i].Logs = append([]rpcLog{d.m.rcs[i].Logs[0]}, d.m.rcs[i].Logs...)
			d.claimLog(i, 1)
		}
	})},
	{"log_moved_to_other_tx", onLog(func(r *rand.Rand, d *draft, i, j int) {
		k := (i + 1) % len(d.m.rcs)
		d.own(k)
		d.m.rcs[k].Logs = append(d.m.rcs[k].Logs, d.m.rcs[i].Logs[j])
		d.claimLog(k, len(d.m.rcs[k].Logs)-1)
		if k == i {
			d.m.rcs[i].Logs[j].Data = word32(big.NewInt(1))
		}
	})},
	{"receipts_swapped", onLog(func(r *rand.Rand, d *draft, i, j int) {
		k := (i + 1) % len(d.m.rcs)
		d.m.rcs[i], d.m.rcs[k] = d.m.rcs[k], d.m.rcs[i]
		d.claimLog(k, j)
		if k == i {
			d.m.rcs[i].Logs[j].Data = word32(big.NewInt(1))
		}
	})},
	{"receipt_dropped", onLog(func(r *rand.Rand, d *draft, i, j int) {
		d.claimLog(i, j)
		k := r.IntN(len(d.m.rcs))
		d.m.rcs = append(d.m.rcs[:k:k], d.m.rcs[k+1:]...)
		if r.IntN(2) == 0 {
			d.m.txs = append(d.m.txs[:k:k], d.m.txs[k+1:]...)
		}
		if n := *d.c.Log; k < i && n > 0 {
			n--
			d.c.Log = &n
		}
	})},
	{"status_flipped", func(r *rand.Rand, d *draft) bool {
		for i := range d.m.rcs {
			if d.m.rcs[i].Status == "0x0" && num(d.str(i, "value")).Sign() > 0 && d.str(i, "to") != "" {
				d.m.rcs[i].Status = "0x1"
				d.claimTx(i)
				return true
			}
		}
		return false
	}},
	{"receipt_gas_type_bloom", onLog(func(r *rand.Rand, d *draft, i, j int) {
		rc := &d.m.rcs[i]
		switch r.IntN(4) {
		case 0:
			rc.Cumulative = fmt.Sprintf("0x%x", r.Uint32())
		case 1:
			rc.Type = fmt.Sprintf("0x%x", r.IntN(300))
		case 2:
			rc.Bloom = flipHex(r, rc.Bloom)
		case 3:
			rc.Status = []string{"0x2", "", "0x01", "0x101"}[r.IntN(4)]
		}
		d.m.rcs[i].Logs[j].Data = word32(big.NewInt(1 + r.Int64()))
		d.claimLog(i, j)
	})},
	{"tx_value", onTx(func(r *rand.Rand, d *draft, i int) {
		d.setTx(i, "value", quote(fmt.Sprintf("0x%x", 1+r.Uint64()>>1)))
		d.claimTx(i)
	})},
	{"tx_to", onTx(func(r *rand.Rand, d *draft, i int) {
		d.setTx(i, "to", quote(randAddr(r)))
		d.claimTx(i)
	})},
	{"tx_input_nonce_gas", onTx(func(r *rand.Rand, d *draft, i int) {
		k := []string{"input", "nonce", "gas"}[r.IntN(3)]
		d.setTx(i, k, quote(map[bool]string{true: "0xdeadbeef", false: "0x1234"}[k == "input"]))
		d.setTx(i, "value", quote("0xde0b6b3a7640000"))
		d.claimTx(i)
	})},
	{"tx_signature", onTx(func(r *rand.Rand, d *draft, i int) {
		k := []string{"r", "s", "v"}[r.IntN(3)]
		d.setTx(i, k, quote(map[bool]string{true: "0x1b", false: "0x" + strings.Repeat("7", 64)}[k == "v"]))
		d.claimTx(i)
		d.c.From = randAddr(r)
	})},
	{"tx_type", onTx(func(r *rand.Rand, d *draft, i int) {
		t := fmt.Sprintf("0x%x", r.IntN(8))
		d.setTx(i, "type", quote(t))
		d.m.rcs[i].Type = t
		d.setTx(i, "to", quote(randAddr(r)))
		d.claimTx(i)
	})},
	{"tx_invented", onTx(func(r *rand.Rand, d *draft, i int) {
		d.m.txs = append(d.m.txs[:len(d.m.txs):len(d.m.txs)], d.m.txs[i])
		rc := d.m.rcs[i]
		rc.Cumulative = fmt.Sprintf("0x%x", num(d.m.rcs[len(d.m.rcs)-1].Cumulative).Uint64()+21000)
		d.m.rcs = append(d.m.rcs[:len(d.m.rcs):len(d.m.rcs)], rc)
		k := len(d.m.txs) - 1
		d.setTx(k, "to", quote(randAddr(r)))
		d.claimTx(k)
	})},
}

// textEdits change the reply text only. The claim is a lie told by the edit,
// or any claim at all.
var textEdits = []replyEdit{
	{"json_repeated_tx_field", onTx(func(r *rand.Rand, d *draft, i int) {
		d.claimTx(i)
		k := []string{"value", "to", "VALUE", "To"}[r.IntN(4)]
		v := `"0x64"`
		if strings.EqualFold(k, "to") {
			d.c.To = randAddr(r)
			v = `"` + d.c.To + `"`
		} else {
			d.c.Amount = "100"
		}
		first := r.IntN(2) == 0
		d.post = func(b, rc []byte) ([]byte, []byte) {
			at := []byte(`"hash":` + string(d.m.txs[i]["hash"]))
			if j := bytes.LastIndex(b, at); j >= 0 {
				if first {
					j = bytes.LastIndexByte(b[:j], '{') + 1
				}
				b = append(append(append([]byte{}, b[:j]...), `"`+k+`":`+v+`,`...), b[j:]...)
			}
			return b, rc
		}
	})},
	{"json_repeated_logs", onLog(func(r *rand.Rand, d *draft, i, j int) {
		old := d.m.rcs[i].Logs[j].Data
		d.m.rcs[i].Logs[j].Data = word32(big.NewInt(1 + r.Int64()))
		d.claimLog(i, j)
		forged, _ := json.Marshal(d.m.rcs[i].Logs)
		d.m.rcs[i].Logs[j].Data = old
		k := []string{"logs", "Logs", "log\u017f"}[r.IntN(3)]
		d.post = func(b, rc []byte) ([]byte, []byte) {
			return b, bytes.ReplaceAll(rc, []byte(`"logs":`), slices.Concat([]byte(strconv.Quote(k)+":"), forged, []byte(`,"logs":`)))
		}
	})},
	{"json_judge_fields", onLog(func(r *rand.Rand, d *draft, i, j int) { // fields that the guard derives itself
		d.claimLog(i, j)
		n := *d.c.Log + 1
		d.c.Log = &n
		d.post = func(b, rc []byte) ([]byte, []byte) {
			return bytes.ReplaceAll(b, []byte(`"nonce":`), []byte(`"ID":"0x01","Raw":"AA==","Opaque":true,"Header":{},"Txs":[],"nonce":`)),
				bytes.ReplaceAll(rc, []byte(`"status":`), []byte(`"FirstLog":1,"GasUsed":21000,"-":1,"root":"0x01","status":`))
		}
	})},
	{"header_roots_only", onLog(func(r *rand.Rand, d *draft, i, j int) { // forged receipts and root under the old hash
		d.m.rcs[i].Logs[j].Data = word32(big.NewInt(1 + r.Int64()))
		d.claimLog(i, j)
		old := d.m.header["hash"]
		if d.m.reseal() == nil {
			d.m.header["hash"] = old
		}
	})},
	{"header_field", onLog(func(r *rand.Rand, d *draft, i, j int) {
		d.claimLog(i, j)
		d.c.Amount = addTo(d.c.Amount, 1)
		ks := []string{"number", "stateRoot", "parentHash", "requestsHash", "blobGasUsed", "extraData", "logsBloom", "timestamp"}
		k := ks[r.IntN(len(ks))]
		switch r.IntN(3) {
		case 0:
			delete(d.m.header, k)
		case 1:
			d.m.header[k] = json.RawMessage("null")
		case 2:
			d.m.header["blockAccessListHash"] = d.m.header["requestsHash"]
			delete(d.m.header, "requestsHash")
		}
	})},
	{"digit_flip_block", func(r *rand.Rand, d *draft) bool {
		d.post = func(b, rc []byte) ([]byte, []byte) { return flipDigits(r, b), rc }
		return true
	}},
	{"digit_flip_receipts", func(r *rand.Rand, d *draft) bool {
		d.post = func(b, rc []byte) ([]byte, []byte) { return b, flipDigits(r, rc) }
		return true
	}},
	{"bit_flip", func(r *rand.Rand, d *draft) bool {
		d.post = func(b, rc []byte) ([]byte, []byte) {
			b, rc = bytes.Clone(b), bytes.Clone(rc)
			t := b
			if r.IntN(2) == 0 {
				t = rc
			}
			t[r.IntN(len(t))] ^= 1 << r.IntN(8)
			return b, rc
		}
		return true
	}},
	{"piece_cut_or_repeated", func(r *rand.Rand, d *draft) bool {
		d.post = func(b, rc []byte) ([]byte, []byte) {
			i := r.IntN(len(rc))
			j := min(len(rc), i+r.IntN(200))
			if r.IntN(2) == 0 {
				return b, append(bytes.Clone(rc[:i]), rc[j:]...)
			}
			return b, append(bytes.Clone(rc[:j]), rc[i:]...)
		}
		return true
	}},
}

// flipDigits changes one to three hex digits inside 0x values.
func flipDigits(r *rand.Rand, b []byte) []byte {
	b = bytes.Clone(b)
	if !bytes.ContainsAny(b, hexDigits) {
		return b
	}
	for n := 1 + r.IntN(3); n > 0; {
		i := r.IntN(len(b))
		if c := bytes.IndexByte([]byte(hexDigits), b[i]); c >= 0 {
			b[i] = hexDigits[(c+1+r.IntN(15))%16]
			n--
		}
	}
	return b
}

// forgedID is the hash that transaction i has after an edit.
func forgedID(t map[string]json.RawMessage) (string, bool) {
	b, err := json.Marshal(t)
	if err != nil {
		return "", false
	}
	var x eth.Tx
	if json.Unmarshal(b, &x) != nil || x.Seal() != nil {
		return "", false
	}
	return x.ID.String(), true
}
