package main

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"strings"
)

type claim struct {
	Chain                       uint64
	Asset, Tx, From, To, Amount string // From "" means not stated
	Log                         *uint64
	bad                         bool   // no strict reader accepts the text
	raw                         string // the text, if it is not the usual one
}

func claimOf(p payment, withFrom bool) *claim {
	c := &claim{Chain: 1, Asset: p.asset, Tx: p.tx, To: p.to, Amount: p.amount}
	if withFrom {
		c.From = p.from
	}
	if p.log >= 0 {
		l := uint64(p.log)
		c.Log = &l
	}
	return c
}

func (c *claim) fields() []string {
	f := []string{fmt.Sprintf(`"chain_id":%d`, c.Chain), `"asset":"` + c.Asset + `"`, `"tx_hash":"` + c.Tx + `"`, `"to":"` + c.To + `"`, `"amount":"` + c.Amount + `"`}
	if c.From != "" {
		f = append(f, `"from":"`+c.From+`"`)
	}
	if c.Log != nil {
		f = append(f, fmt.Sprintf(`"log_index":%d`, *c.Log))
	}
	return f
}

func (c *claim) text() []byte {
	if c.raw != "" {
		return []byte(c.raw)
	}
	return []byte("{" + strings.Join(c.fields(), ",") + "}")
}

func (c *claim) setRaw(bad bool, f ...string) { c.bad, c.raw = bad, "{"+strings.Join(f, ",")+"}" }

const hexDigits = "0123456789abcdef"

// flipHex changes one digit of a 0x string, never to the same digit.
func flipHex(r *rand.Rand, s string) string {
	if len(s) < 3 {
		return s
	}
	i := 2 + r.IntN(len(s)-2)
	d := strings.IndexByte(hexDigits, s[i])
	return s[:i] + string(hexDigits[(d+1+r.IntN(15))%16]) + s[i+1:]
}

func addTo(s string, d int64) string {
	v, _ := new(big.Int).SetString(s, 10)
	return v.Add(v, big.NewInt(d)).String()
}

// set is what the claim mutations draw from.
type set struct{ pays, ghosts []payment }

func (s *set) pick(r *rand.Rand) payment { return s.pays[r.IntN(len(s.pays))] }

type claimEdit struct {
	name string
	do   func(r *rand.Rand, s *set, c *claim)
}

var claimEdits = []claimEdit{
	{"amount+1", func(r *rand.Rand, s *set, c *claim) { c.Amount = addTo(c.Amount, 1) }},
	{"amount-1", func(r *rand.Rand, s *set, c *claim) { c.Amount = addTo(c.Amount, -1) }},
	{"amount_x10", func(r *rand.Rand, s *set, c *claim) { c.Amount += "0" }},
	{"amount_/10", func(r *rand.Rand, s *set, c *claim) { c.Amount = c.Amount[:max(1, len(c.Amount)-1)] }},
	{"amount_digit", func(r *rand.Rand, s *set, c *claim) {
		i := r.IntN(len(c.Amount))
		c.Amount = c.Amount[:i] + string('0'+(c.Amount[i]-'0'+1+byte(r.IntN(9)))%10) + c.Amount[i+1:]
	}},
	{"amount_mod_2^256", func(r *rand.Rand, s *set, c *claim) {
		v, _ := new(big.Int).SetString(c.Amount, 10)
		c.Amount = v.Add(v, new(big.Int).Lsh(big.NewInt(1), 256)).String()
	}},
	{"amount_mod_2^64", func(r *rand.Rand, s *set, c *claim) {
		v, _ := new(big.Int).SetString(c.Amount, 10)
		c.Amount = v.Add(v, new(big.Int).Lsh(big.NewInt(1), 64)).String()
	}},
	{"amount_of_another", func(r *rand.Rand, s *set, c *claim) { c.Amount = s.pick(r).amount }},
	{"amount_form", func(r *rand.Rand, s *set, c *claim) {
		c.Amount = []string{"0" + c.Amount, "+" + c.Amount, "-" + c.Amount, c.Amount + ".0", " " + c.Amount, c.Amount + "e1", "0x" + c.Amount, ""}[r.IntN(8)]
	}},
	{"to_digit", func(r *rand.Rand, s *set, c *claim) { c.To = flipHex(r, c.To) }},
	{"to_of_another", func(r *rand.Rand, s *set, c *claim) { c.To = s.pick(r).to }},
	{"to_is_from", func(r *rand.Rand, s *set, c *claim) { c.To, c.From = c.From, c.To }},
	{"to_is_token", func(r *rand.Rand, s *set, c *claim) { c.To = s.pick(r).asset }},
	{"to_zero", func(r *rand.Rand, s *set, c *claim) { c.To = "0x" + strings.Repeat("0", 40) }},
	{"from_digit", func(r *rand.Rand, s *set, c *claim) { c.From = flipHex(r, c.From) }},
	{"from_of_another", func(r *rand.Rand, s *set, c *claim) { c.From = s.pick(r).from }},
	{"tx_digit", func(r *rand.Rand, s *set, c *claim) { c.Tx = flipHex(r, c.Tx) }},
	{"tx_of_another", func(r *rand.Rand, s *set, c *claim) { c.Tx = s.pick(r).tx }},
	{"log_near", func(r *rand.Rand, s *set, c *claim) {
		l := uint64(r.IntN(8))
		if c.Log != nil {
			l = *c.Log + uint64(1+r.IntN(3))*uint64(1-2*int64(r.IntN(2)))
		}
		c.Log = &l
	}},
	{"log_any", func(r *rand.Rand, s *set, c *claim) { l := r.Uint64() >> r.IntN(64); c.Log = &l }},
	{"log_missing", func(r *rand.Rand, s *set, c *claim) { c.Log = nil }},
	{"tx_and_log_of_another", func(r *rand.Rand, s *set, c *claim) {
		o := claimOf(s.pick(r), true)
		c.Tx, c.Log = o.Tx, o.Log
	}},
	{"asset_digit", func(r *rand.Rand, s *set, c *claim) {
		if c.Asset != "ETH" {
			c.Asset = flipHex(r, c.Asset)
		} else {
			c.Asset = "eth"
		}
	}},
	{"asset_of_another", func(r *rand.Rand, s *set, c *claim) { c.Asset = s.pick(r).asset }},
	{"asset_ETH_for_token", func(r *rand.Rand, s *set, c *claim) {
		if c.Asset != "ETH" {
			c.Asset, c.Log = "ETH", nil
		} else {
			l := uint64(0)
			c.Asset, c.Log = "0xfffffffffffffffffffffffffffffffffffffffe", &l
		}
	}},
	{"chain", func(r *rand.Rand, s *set, c *claim) {
		c.Chain = []uint64{0, 2, 10, 56, 137, 8453, 1 << 32, 1<<63 + 1}[r.IntN(8)]
	}},
	{"never_paid", func(r *rand.Rand, s *set, c *claim) { // failed transaction, NFT, approval, deposit log
		if len(s.ghosts) > 0 {
			*c = *claimOf(s.ghosts[r.IntN(len(s.ghosts))], r.IntN(2) == 0)
		} else {
			c.Amount = addTo(c.Amount, 7)
		}
	}},
	{"two_fields_of_another", func(r *rand.Rand, s *set, c *claim) {
		o := s.pick(r)
		c.Amount, c.To = o.amount, o.to
		if r.IntN(2) == 0 {
			c.From = o.from
		}
	}},
	{"text_repeated_field", func(r *rand.Rand, s *set, c *claim) {
		f, o := c.fields(), claimOf(s.pick(r), true).fields()
		c.setRaw(true, append(f, o[r.IntN(5)])...)
	}},
	{"text_repeated_field_folded", func(r *rand.Rand, s *set, c *claim) { // Go matches these keys without case
		v := s.pick(r)
		k := []string{`"Asset":"` + v.asset, `"a\u017fset":"` + v.asset, "\"as\u017fet\":\"" + v.asset, `"tx_ha\u017fh":"` + v.tx, "\"tx_ha\u017fh\":\"" + v.tx, `"TX_HASH":"` + v.tx}[r.IntN(6)] + `"`
		if f := c.fields(); r.IntN(2) == 0 {
			c.setRaw(true, append(f, k)...)
		} else {
			c.setRaw(true, append([]string{k}, f...)...)
		}
	}},
	{"text_null_field", func(r *rand.Rand, s *set, c *claim) {
		f := c.fields()
		i := r.IntN(5)
		f[i] = f[i][:strings.IndexByte(f[i], ':')+1] + "null"
		c.setRaw(true, f...)
	}},
	{"text_null_to_zero_address", func(r *rand.Rand, s *set, c *claim) { // no recipient is stated at all
		for range 64 {
			if p := s.pick(r); strings.Trim(p.to[2:], "0") == "" {
				c = claimInto(c, p)
				break
			}
		}
		f := c.fields()
		f[3] = `"to":null`
		c.setRaw(true, f...)
	}},
	{"text_unknown_or_trailing", func(r *rand.Rand, s *set, c *claim) {
		t := string(c.text())
		c.bad = true
		c.raw = []string{t + t, t + "x", "[" + t + "]", t[:len(t)-1] + `,"memo":1}`, t[:len(t)-1], t[:len(t)-1] + `,"token":null}`}[r.IntN(6)]
	}},
}

func claimInto(c *claim, p payment) *claim { *c = *claimOf(p, true); return c }
